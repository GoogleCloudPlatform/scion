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
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/chat"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubsync"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func withMockTriggerPresetHub(t *testing.T, handler http.HandlerFunc, credKind hubsync.CredentialKind) {
	t.Helper()
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)

	client, err := hubclient.New(ts.URL)
	require.NoError(t, err)

	origTriggerFn := triggerHubContextFn
	origPresetFn := triggerPresetHubContextFn
	t.Cleanup(func() {
		triggerHubContextFn = origTriggerFn
		triggerPresetHubContextFn = origPresetFn
	})

	hubCtx := &HubContext{
		Client:         client,
		Endpoint:       ts.URL,
		CredentialKind: credKind,
	}
	triggerHubContextFn = func() (*HubContext, string, context.Context, context.CancelFunc, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		return hubCtx, "proj-1", ctx, cancel, nil
	}
	triggerPresetHubContextFn = func() (*HubContext, context.Context, context.CancelFunc, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		return hubCtx, ctx, cancel, nil
	}
}

func resetTriggerPresetFlags(t *testing.T) {
	t.Helper()
	origFormat := outputFormat
	origJSON := outputJSONFlag
	origListSource := triggerPresetListSource
	origName := triggerPresetApplyName
	origDesc := triggerPresetApplyDescription
	origFields := triggerPresetApplyFields
	origPR := triggerPresetApplyPR
	origAction := triggerPresetApplyAction
	origAgent := triggerPresetApplyAgent
	origMsgSelf := triggerPresetApplyMessageSelf
	origMsg := triggerPresetApplyMessage
	origInterrupt := triggerPresetApplyInterrupt
	origWake := triggerPresetApplyWake
	origPlain := triggerPresetApplyPlain
	origDispatch := triggerPresetApplyDispatch
	origDispatchFlags := triggerPresetApplyDispatchFlags
	origComment := triggerPresetApplyComment
	origReplyInThread := triggerPresetApplyReplyInThread
	origEmoji := triggerPresetApplyEmoji
	origByAnswer := triggerPresetApplyByAnswer
	origDryRun := triggerPresetApplyDryRun
	origStrict := triggerPresetApplyStrict
	origEnableChatSource := triggerPresetApplyEnableChatSource
	t.Cleanup(func() {
		outputFormat = origFormat
		outputJSONFlag = origJSON
		triggerPresetListSource = origListSource
		triggerPresetApplyName = origName
		triggerPresetApplyDescription = origDesc
		triggerPresetApplyFields = origFields
		triggerPresetApplyPR = origPR
		triggerPresetApplyAction = origAction
		triggerPresetApplyAgent = origAgent
		triggerPresetApplyMessageSelf = origMsgSelf
		triggerPresetApplyMessage = origMsg
		triggerPresetApplyInterrupt = origInterrupt
		triggerPresetApplyWake = origWake
		triggerPresetApplyPlain = origPlain
		triggerPresetApplyDispatch = origDispatch
		triggerPresetApplyDispatchFlags = origDispatchFlags
		triggerPresetApplyComment = origComment
		triggerPresetApplyReplyInThread = origReplyInThread
		triggerPresetApplyEmoji = origEmoji
		triggerPresetApplyByAnswer = origByAnswer
		triggerPresetApplyDryRun = origDryRun
		triggerPresetApplyStrict = origStrict
		triggerPresetApplyEnableChatSource = origEnableChatSource
	})
	outputFormat = ""
	outputJSONFlag = false
	triggerPresetListSource = ""
	triggerPresetApplyName = ""
	triggerPresetApplyDescription = ""
	triggerPresetApplyFields = nil
	triggerPresetApplyPR = ""
	triggerPresetApplyAction = "message"
	triggerPresetApplyAgent = ""
	triggerPresetApplyMessageSelf = false
	triggerPresetApplyMessage = ""
	triggerPresetApplyInterrupt = false
	triggerPresetApplyWake = false
	triggerPresetApplyPlain = false
	triggerPresetApplyDispatch = false
	triggerPresetApplyDispatchFlags = dispatchAgentFlagValues{}
	triggerPresetApplyComment = ""
	triggerPresetApplyReplyInThread = false
	triggerPresetApplyEmoji = ""
	triggerPresetApplyByAnswer = nil
	triggerPresetApplyDryRun = false
	triggerPresetApplyStrict = false
	triggerPresetApplyEnableChatSource = false
}

func TestTriggerPresetCLI_ListShowAndSanitization(t *testing.T) {
	resetTriggerPresetFlags(t)

	var seenSource string
	mockPresets := []hubclient.TriggerPreset{
		{
			ID:          "github.command",
			Source:      "github",
			Version:     1,
			Title:       "Slash command \x1b[31mevil\x1b[0m",
			Description: "Matches @app /command\u202e spoofing",
			ActionKinds: []string{"dispatch_agent", "message", "github.comment"},
			Fields: []hubclient.TriggerPresetField{
				{Name: "command", Type: "string", Required: true, Help: "Slash command name"},
				{Name: "on", Type: "enum", Enum: []string{"pull_request", "issue", "any"}, Default: "pull_request", Help: "Target type"},
				{Name: "allow_bots", Type: "bool", Default: false, Help: "Allow bot senders"},
			},
		},
	}

	withMockTriggerPresetHub(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/trigger-presets" {
			seenSource = r.URL.Query().Get("source")
			_ = json.NewEncoder(w).Encode(mockPresets)
			return
		}
		http.NotFound(w, r)
	}, hubsync.CredentialKindOAuth)

	// 1. list with --source github
	triggerPresetListSource = "github"
	listOut := captureStdout(t, func() {
		require.NoError(t, runTriggerPresetList(triggerPresetListCmd, nil))
	})
	assert.Equal(t, "github", seenSource)
	assert.Contains(t, listOut, "github.command")
	assert.NotContains(t, listOut, "\x1b[31m", "ANSI escape sequences must be sanitized")

	// 2. list --json
	outputJSONFlag = true
	listJSON := captureStdout(t, func() {
		require.NoError(t, runTriggerPresetList(triggerPresetListCmd, nil))
	})
	assert.NotContains(t, listJSON, "\x1b", "JSON output must escape control chars")
	assert.NotContains(t, listJSON, "\u202e", "JSON output must escape bidi override")
	var decodedList []hubclient.TriggerPreset
	require.NoError(t, json.Unmarshal([]byte(listJSON), &decodedList))
	require.Len(t, decodedList, 1)

	// 3. show text
	outputJSONFlag = false
	showOut := captureStdout(t, func() {
		require.NoError(t, runTriggerPresetShow(triggerPresetShowCmd, []string{"github.command"}))
	})
	assert.Contains(t, showOut, "Preset: github.command")
	assert.Contains(t, showOut, "pull_request|issue|any")
	assert.NotContains(t, showOut, "\x1b[31m")
	assert.NotContains(t, showOut, "\u202e")

	// 4. show unknown preset
	err := runTriggerPresetShow(triggerPresetShowCmd, []string{"github.nope"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

func TestTriggerPresetCLI_ApplyDryRunFieldCoercionAndActionValidation(t *testing.T) {
	resetTriggerPresetFlags(t)

	var seenCompileReq hubclient.CompileTriggerPresetRequest
	var createCalled bool

	schema := hubclient.TriggerPreset{
		ID:      "github.command",
		Source:  "github",
		Version: 1,
		Title:   "Slash command",
		Fields: []hubclient.TriggerPresetField{
			{Name: "command", Type: "string", Required: true},
			{Name: "on", Type: "enum", Enum: []string{"pull_request", "issue", "any"}},
			{Name: "allowed_associations", Type: "list"},
			{Name: "allow_bots", Type: "bool"},
		},
	}
	compiledResp := hubclient.CompiledTriggerPreset{
		Match: hubclient.CompiledTriggerMatch{
			Types: []string{"github.issue_comment.created"},
			Rules: []hubclient.CompiledTriggerRule{
				{Dialect: "cel", Expr: "event.attributes.command == 'review'"},
			},
		},
		Subject: hubclient.CompiledTriggerSubject{Mode: "new"},
		Form: hubclient.CompiledTriggerForm{
			Preset:  "github.command",
			Version: 1,
			Fields: map[string]any{
				"command":              "review",
				"on":                   "pull_request",
				"allowed_associations": []string{"OWNER", "MEMBER"},
				"allow_bots":           true,
			},
		},
	}

	withMockTriggerPresetHub(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/trigger-presets":
			_ = json.NewEncoder(w).Encode([]hubclient.TriggerPreset{schema})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/trigger-presets/compile":
			require.NoError(t, json.NewDecoder(r.Body).Decode(&seenCompileReq))
			_ = json.NewEncoder(w).Encode(compiledResp)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/triggers":
			createCalled = true
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(hubclient.Trigger{ID: "tr-1"})
		default:
			http.NotFound(w, r)
		}
	}, hubsync.CredentialKindOAuth)

	// 1. --dry-run coerces bool and list fields, prints compiled rule, and does not create.
	triggerPresetApplyDryRun = true
	triggerPresetApplyFields = []string{
		"command=review",
		"on=pull_request",
		"allowed_associations=OWNER,MEMBER",
		"allow_bots=true",
	}
	dryOut := captureStdout(t, func() {
		require.NoError(t, runTriggerPresetApply(triggerPresetApplyCmd, []string{"github.command"}))
	})
	assert.False(t, createCalled, "--dry-run must not call Create")
	assert.Equal(t, "github.command", seenCompileReq.Preset)
	assert.Equal(t, "review", seenCompileReq.Fields["command"])
	assert.Equal(t, true, seenCompileReq.Fields["allow_bots"])
	assert.Equal(t, []any{"OWNER", "MEMBER"}, seenCompileReq.Fields["allowed_associations"])
	assert.Contains(t, dryOut, "Compiled preset: github.command (v1)")
	assert.Contains(t, dryOut, `1/1 [cel] "event.attributes.command == 'review'"`)

	// 2. Validate github.comment and dispatch-agent required flags and invalid combinations.
	triggerPresetApplyDryRun = false
	triggerPresetApplyAction = "github.comment"
	triggerPresetApplyName = "gh-comment-missing-body"
	err := runTriggerPresetApply(triggerPresetApplyCmd, []string{"github.command"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--comment is required")

	triggerPresetApplyAction = "message"
	triggerPresetApplyReplyInThread = true
	err = runTriggerPresetApply(triggerPresetApplyCmd, []string{"github.command"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--reply-in-thread requires --comment")
	triggerPresetApplyReplyInThread = false

	triggerPresetApplyDispatch = true
	triggerPresetApplyComment = "hello"
	err = runTriggerPresetApply(triggerPresetApplyCmd, []string{"github.command"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--dispatch and --comment cannot be used together")
	triggerPresetApplyComment = ""

	triggerPresetApplyName = "pr-dispatch"
	err = runTriggerPresetApply(triggerPresetApplyCmd, []string{"github.command"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--template is required")
	triggerPresetApplyDispatch = false
	triggerPresetApplyName = ""

	// 3. Invalid --field syntax and invalid bool value return usage errors.
	triggerPresetApplyAction = "message"
	triggerPresetApplyDryRun = true
	triggerPresetApplyFields = []string{"not-a-pair"}
	err = runTriggerPresetApply(triggerPresetApplyCmd, []string{"github.command"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "expected key=value")

	triggerPresetApplyFields = []string{"allow_bots=maybe"}
	err = runTriggerPresetApply(triggerPresetApplyCmd, []string{"github.command"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid boolean value")
}

func TestTriggerPresetCLI_ApplyCarriesReuseAndCoalesceWindow(t *testing.T) {
	resetTriggerPresetFlags(t)

	var (
		createCalled bool
		seenCreate   hubclient.CreateTriggerRequest
	)
	schema := hubclient.TriggerPreset{
		ID:      "github.pr_updated",
		Source:  "github",
		Version: 1,
		Title:   "PR updated",
	}
	compiledResp := hubclient.CompiledTriggerPreset{
		Match: hubclient.CompiledTriggerMatch{
			Types: []string{"github.pull_request.synchronize"},
			Rules: []hubclient.CompiledTriggerRule{
				{Dialect: "cel", Expr: "event.attributes.sender_type != 'Bot'"},
			},
		},
		Subject: hubclient.CompiledTriggerSubject{
			Mode:           "reuse",
			CoalesceWindow: "30s",
		},
		Form: hubclient.CompiledTriggerForm{
			Preset:  "github.pr_updated",
			Version: 1,
			Fields:  map[string]any{"coalesce_window": "30s"},
		},
	}

	withMockTriggerPresetHub(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/trigger-presets":
			_ = json.NewEncoder(w).Encode([]hubclient.TriggerPreset{schema})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/trigger-presets/compile":
			_ = json.NewEncoder(w).Encode(compiledResp)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/triggers":
			createCalled = true
			require.NoError(t, json.NewDecoder(r.Body).Decode(&seenCreate))
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(hubclient.Trigger{
				ID:      "tr-1",
				Name:    seenCreate.Name,
				Source:  seenCreate.Source,
				Match:   *seenCreate.Match,
				Action:  seenCreate.Action,
				Subject: *seenCreate.Subject,
				Status:  "active",
			})
		default:
			http.NotFound(w, r)
		}
	}, hubsync.CredentialKindOAuth)

	// --dry-run previews the compiled rule with reuse and coalesce_window.
	triggerPresetApplyDryRun = true
	dryOut := captureStdout(t, func() {
		require.NoError(t, runTriggerPresetApply(triggerPresetApplyCmd, []string{"github.pr_updated"}))
	})
	assert.Contains(t, dryOut, "mode=reuse, coalesce_window=30s")
	assert.False(t, createCalled)

	// Applying without --dry-run carries mode=reuse and coalesce_window=30s into Create.
	triggerPresetApplyDryRun = false
	triggerPresetApplyName = "pr-updated-trigger"
	triggerPresetApplyAgent = "lead"
	triggerPresetApplyMessage = "Handle PR update"
	applyOut := captureStdout(t, func() {
		require.NoError(t, runTriggerPresetApply(triggerPresetApplyCmd, []string{"github.pr_updated"}))
	})
	require.True(t, createCalled, "apply must call Create with compiled subject policy")
	require.NotNil(t, seenCreate.Subject)
	assert.Equal(t, "reuse", seenCreate.Subject.Mode)
	assert.Equal(t, "30s", seenCreate.Subject.CoalesceWindow)
	assert.Contains(t, applyOut, "Trigger created: tr-1")
	assert.Contains(t, applyOut, "Coalesce: 30s")
}

func TestTriggerPresetCLI_ApplyWideningWarningAndStrict(t *testing.T) {
	schema := hubclient.TriggerPreset{
		ID:      "github.command",
		Source:  "github",
		Version: 1,
		Title:   "Slash command",
		Fields: []hubclient.TriggerPresetField{
			{Name: "command", Type: "string", Required: true},
			{Name: "allowed_associations", Type: "list"},
			{Name: "include_forks", Type: "bool"},
			{Name: "allow_bots", Type: "bool"},
		},
	}

	type testCase struct {
		name        string
		formFields  map[string]any
		dispatch    bool
		dryRun      bool
		strict      bool
		wantWarn    bool
		wantWarnSub string
		wantErr     bool
		wantCreate  bool
	}

	cases := []testCase{
		{
			name: "default_trusted_dispatch_no_warning",
			formFields: map[string]any{
				"command":              "review",
				"allowed_associations": []string{"OWNER", "MEMBER", "COLLABORATOR"},
				"include_forks":        false,
				"allow_bots":           false,
			},
			dispatch:   true,
			strict:     true,
			wantWarn:   false,
			wantErr:    false,
			wantCreate: true,
		},
		{
			name: "forks_and_bots_with_message_action_no_warning",
			formFields: map[string]any{
				"command":              "review",
				"allowed_associations": []string{"OWNER", "MEMBER"},
				"include_forks":        true,
				"allow_bots":           true,
			},
			dispatch:   false,
			strict:     true,
			wantWarn:   false,
			wantErr:    false,
			wantCreate: true,
		},
		{
			name: "untrusted_association_warns_without_strict",
			formFields: map[string]any{
				"command":              "review",
				"allowed_associations": []string{"OWNER", "MEMBER", "COLLABORATOR", "CONTRIBUTOR"},
				"include_forks":        false,
				"allow_bots":           false,
			},
			dispatch:    false,
			strict:      false,
			wantWarn:    true,
			wantWarnSub: "CONTRIBUTOR",
			wantErr:     false,
			wantCreate:  true,
		},
		{
			name: "untrusted_association_fails_with_strict",
			formFields: map[string]any{
				"command":              "review",
				"allowed_associations": []string{"OWNER", "NONE"},
				"include_forks":        false,
				"allow_bots":           false,
			},
			dispatch:    false,
			strict:      true,
			wantWarn:    true,
			wantWarnSub: "NONE",
			wantErr:     true,
			wantCreate:  false,
		},
		{
			name: "include_forks_with_dispatch_warns_without_strict",
			formFields: map[string]any{
				"command":              "review",
				"allowed_associations": []string{"OWNER", "MEMBER", "COLLABORATOR"},
				"include_forks":        true,
				"allow_bots":           false,
			},
			dispatch:    true,
			strict:      false,
			wantWarn:    true,
			wantWarnSub: "include_forks",
			wantErr:     false,
			wantCreate:  true,
		},
		{
			name: "include_forks_with_dispatch_fails_with_strict",
			formFields: map[string]any{
				"command":              "review",
				"allowed_associations": []string{"OWNER", "MEMBER", "COLLABORATOR"},
				"include_forks":        true,
				"allow_bots":           false,
			},
			dispatch:    true,
			strict:      true,
			wantWarn:    true,
			wantWarnSub: "include_forks",
			wantErr:     true,
			wantCreate:  false,
		},
		{
			name: "allow_bots_with_dispatch_warns_and_fails_with_strict",
			formFields: map[string]any{
				"command":              "review",
				"allowed_associations": []string{"OWNER", "MEMBER", "COLLABORATOR"},
				"include_forks":        false,
				"allow_bots":           true,
			},
			dispatch:    true,
			strict:      true,
			wantWarn:    true,
			wantWarnSub: "allow_bots",
			wantErr:     true,
			wantCreate:  false,
		},
		{
			name: "dry_run_with_dispatch_forks_warns_and_fails_with_strict",
			formFields: map[string]any{
				"command":              "review",
				"allowed_associations": []string{"OWNER"},
				"include_forks":        true,
				"allow_bots":           false,
			},
			dispatch:    true,
			dryRun:      true,
			strict:      true,
			wantWarn:    true,
			wantWarnSub: "include_forks",
			wantErr:     true,
			wantCreate:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetTriggerPresetFlags(t)

			var createCalled bool
			compiledResp := hubclient.CompiledTriggerPreset{
				Match: hubclient.CompiledTriggerMatch{
					Types: []string{"github.issue_comment.created"},
					Rules: []hubclient.CompiledTriggerRule{
						{Dialect: "cel", Expr: "event.attributes.command == 'review'"},
					},
				},
				Subject: hubclient.CompiledTriggerSubject{Mode: "new"},
				Form: hubclient.CompiledTriggerForm{
					Preset:  "github.command",
					Version: 1,
					Fields:  tc.formFields,
				},
			}

			withMockTriggerPresetHub(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/trigger-presets":
					_ = json.NewEncoder(w).Encode([]hubclient.TriggerPreset{schema})
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/trigger-presets/compile":
					_ = json.NewEncoder(w).Encode(compiledResp)
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/triggers":
					createCalled = true
					var req hubclient.CreateTriggerRequest
					require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(hubclient.Trigger{
						ID:     "tr-widen",
						Name:   req.Name,
						Source: req.Source,
						Match:  *req.Match,
						Action: req.Action,
						Status: "active",
					})
				default:
					http.NotFound(w, r)
				}
			}, hubsync.CredentialKindOAuth)

			triggerPresetApplyName = "gh-review"
			triggerPresetApplyDryRun = tc.dryRun
			triggerPresetApplyStrict = tc.strict
			if tc.dispatch {
				triggerPresetApplyDispatch = true
				triggerPresetApplyDispatchFlags = dispatchAgentFlagValues{
					template:    "default",
					task:        "Review PR",
					githubToken: "installation",
				}
			} else {
				triggerPresetApplyAction = "message"
				triggerPresetApplyAgent = "lead"
				triggerPresetApplyMessage = "Handle /review"
			}

			var runErr error
			stderr := captureStderr(t, func() {
				_ = captureStdout(t, func() {
					runErr = runTriggerPresetApply(triggerPresetApplyCmd, []string{"github.command"})
				})
			})

			if tc.wantWarn {
				assert.Contains(t, stderr, "Warning: trigger preset widens eligibility:")
				if tc.wantWarnSub != "" {
					assert.Contains(t, stderr, tc.wantWarnSub)
				}
			} else {
				assert.Empty(t, stderr, "expected no widening warning on stderr")
			}
			if tc.wantErr {
				require.Error(t, runErr)
				assert.EqualError(t, runErr, "preset apply refused by --strict")
			} else {
				require.NoError(t, runErr)
			}
			assert.Equal(t, tc.wantCreate, createCalled)
		})
	}
}

func TestTriggerPreset_JiraListShowAndApply(t *testing.T) {
	resetTriggerPresetFlags(t)

	jiraPresets := []hubclient.TriggerPreset{
		{
			ID:          "jira.asa_mentioned",
			Source:      "jira",
			Version:     1,
			Title:       "ASA @mentioned in a comment",
			Description: "Fires when a Jira comment @mentions the assigned ASA.",
			ActionKinds: []string{"dispatch_agent", "message"},
			Fields: []hubclient.TriggerPresetField{
				{Name: "account_id", Type: "string", Required: true, Help: "Atlassian service account ID"},
				{Name: "project_key", Type: "string", Required: false, Help: "Optional Jira project key"},
				{Name: "action_kind", Type: "enum", Enum: []string{"dispatch_agent", "message"}, Default: "dispatch_agent"},
				{Name: "subject_mode", Type: "enum", Enum: []string{"new", "skip", "reuse"}, Default: "new"},
			},
		},
	}

	var gotCompileReq hubclient.CompileTriggerPresetRequest
	var gotCreateReq hubclient.CreateTriggerRequest

	withMockTriggerPresetHub(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/trigger-presets":
			_ = json.NewEncoder(w).Encode(jiraPresets)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/trigger-presets/compile":
			require.NoError(t, json.NewDecoder(r.Body).Decode(&gotCompileReq))
			_ = json.NewEncoder(w).Encode(hubclient.CompiledTriggerPreset{
				Match: hubclient.CompiledTriggerMatch{
					Types: []string{"jira.comment.created"},
					Rules: []hubclient.CompiledTriggerRule{{
						Dialect: "cel",
						Expr:    `has(event.lists.mentions) && '712020:asa-1' in event.lists.mentions`,
					}},
				},
				Subject: hubclient.CompiledTriggerSubject{Mode: "new"},
				Form: hubclient.CompiledTriggerForm{
					Preset:  "jira.asa_mentioned",
					Version: 1,
					Fields: map[string]any{
						"account_id":   "712020:asa-1",
						"action_kind":  "dispatch_agent",
						"subject_mode": "new",
					},
				},
				SuggestedAction: &hubclient.SuggestedTriggerAction{
					Type:          "dispatch_agent",
					AgentName:     "jira-${event.attributes.issue_id}",
					Template:      "default",
					Task:          "Respond to Jira mention",
					UntrustedVars: []string{"event.attributes.summary"},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/triggers":
			require.NoError(t, json.NewDecoder(r.Body).Decode(&gotCreateReq))
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(hubclient.Trigger{
				ID:     "tr-jira-1",
				Name:   gotCreateReq.Name,
				Source: gotCreateReq.Source,
				Match:  *gotCreateReq.Match,
				Status: "active",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}, hubsync.CredentialKindOAuth)

	// 1. list --source jira
	triggerPresetListSource = "jira"
	var runErr error
	stdout := captureStdout(t, func() {
		runErr = runTriggerPresetList(triggerPresetListCmd, nil)
	})
	require.NoError(t, runErr)
	assert.Contains(t, stdout, "jira.asa_mentioned")

	// 2. show jira.asa_mentioned
	stdout = captureStdout(t, func() {
		runErr = runTriggerPresetShow(triggerPresetShowCmd, []string{"jira.asa_mentioned"})
	})
	require.NoError(t, runErr)
	assert.Contains(t, stdout, "Preset: jira.asa_mentioned")
	assert.Contains(t, stdout, "dispatch_agent, message")

	// 3. apply jira.asa_mentioned --dry-run --json must not leak githubToken
	triggerPresetApplyDryRun = true
	outputJSONFlag = true
	stdout = captureStdout(t, func() {
		runErr = runTriggerPresetApply(triggerPresetApplyCmd, []string{"jira.asa_mentioned"})
	})
	require.NoError(t, runErr)
	assert.NotContains(t, stdout, "githubToken")

	// 4. apply jira.asa_mentioned (message action) passes project_id in CompileTriggerPresetRequest
	triggerPresetApplyDryRun = false
	outputJSONFlag = false
	triggerPresetApplyName = "jira-mention-msg"
	triggerPresetApplyAction = "message"
	triggerPresetApplyAgent = "lead"
	triggerPresetApplyMessage = "Jira mention received"
	stdout = captureStdout(t, func() {
		runErr = runTriggerPresetApply(triggerPresetApplyCmd, []string{"jira.asa_mentioned"})
	})
	require.NoError(t, runErr)
	assert.Equal(t, "proj-1", gotCompileReq.ProjectID, "apply must pass project_id to compile for ASA resolution")
	assert.Equal(t, "jira", gotCreateReq.Source.Kind)
	assert.Equal(t, "message", gotCreateReq.Action.Type)
	assert.Contains(t, stdout, "Trigger created: tr-jira-1")

	// 5. apply jira.asa_mentioned (dispatch_agent action) succeeds without githubToken
	triggerPresetApplyName = "jira-mention-dispatch"
	triggerPresetApplyAction = ""
	triggerPresetApplyDispatch = true
	triggerPresetApplyAgent = ""
	triggerPresetApplyMessage = ""
	triggerPresetApplyDispatchFlags = dispatchAgentFlagValues{
		template: "default",
		task:     "Handle Jira mention",
	}
	stdout = captureStdout(t, func() {
		runErr = runTriggerPresetApply(triggerPresetApplyCmd, []string{"jira.asa_mentioned"})
	})
	require.NoError(t, runErr)
	assert.Equal(t, "proj-1", gotCompileReq.ProjectID)
	assert.Equal(t, "jira", gotCreateReq.Source.Kind)
	assert.Equal(t, "dispatch_agent", gotCreateReq.Action.Type)
	assert.Empty(t, gotCreateReq.Action.GithubToken)
	assert.Contains(t, stdout, "Trigger created: tr-jira-1")
}

func TestTriggerPresetApplyDryRun_SendsLinkedProjectID(t *testing.T) {
	resetTriggerPresetFlags(t)
	var seen hubclient.CompileTriggerPresetRequest
	withMockTriggerPresetHub(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/trigger-presets":
			_ = json.NewEncoder(w).Encode([]hubclient.TriggerPreset{})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/trigger-presets/compile":
			require.NoError(t, json.NewDecoder(r.Body).Decode(&seen))
			_ = json.NewEncoder(w).Encode(hubclient.CompiledTriggerPreset{})
		default:
			http.NotFound(w, r)
		}
	}, hubsync.CredentialKindOAuth)

	// Linked project: the resolved project ID is sent on --dry-run.
	base := triggerPresetHubContextFn
	triggerPresetHubContextFn = func() (*HubContext, context.Context, context.CancelFunc, error) {
		hubCtx, ctx, cancel, err := base()
		if err == nil {
			hubCtx.ProjectID = "proj-1"
		}
		return hubCtx, ctx, cancel, err
	}
	triggerPresetApplyDryRun = true
	captureStdout(t, func() {
		require.NoError(t, runTriggerPresetApply(triggerPresetApplyCmd, []string{"jira.asa_mentioned"}))
	})
	assert.Equal(t, "proj-1", seen.ProjectID)
}

func TestTriggerPresetCLI_ApplyCompileErrorRendering(t *testing.T) {
	cases := []struct {
		name       string
		statusCode int
		body       string
		wantErr    string
	}{
		{
			name:       "403_missing_required_scope_golden",
			statusCode: http.StatusForbidden,
			body:       `{"error":{"code":"forbidden","message":"Missing required scope: project:read"}}`,
			wantErr: "failed to compile trigger preset: forbidden: Missing required scope: project:read (status: 403)\n" +
				"Mint the token with project:read in addition to trigger:create",
		},
		{
			name:       "404_not_found_unchanged",
			statusCode: http.StatusNotFound,
			body:       `{"error":{"code":"not_found","message":"Project not found"}}`,
			wantErr:    "failed to compile trigger preset: not_found: Project not found (status: 404)",
		},
		{
			name:       "403_other_message_unchanged",
			statusCode: http.StatusForbidden,
			body:       `{"error":{"code":"forbidden","message":"Forbidden"}}`,
			wantErr:    "failed to compile trigger preset: forbidden: Forbidden (status: 403)",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetTriggerPresetFlags(t)
			withMockTriggerPresetHub(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/trigger-presets":
					_ = json.NewEncoder(w).Encode([]hubclient.TriggerPreset{})
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/trigger-presets/compile":
					w.WriteHeader(tc.statusCode)
					_, _ = w.Write([]byte(tc.body))
				default:
					http.NotFound(w, r)
				}
			}, hubsync.CredentialKindOAuth)

			triggerPresetApplyName = "test-trigger"
			triggerPresetApplyAgent = "lead"
			triggerPresetApplyMessage = "Handle event"
			err := runTriggerPresetApply(triggerPresetApplyCmd, []string{"github.command"})
			require.Error(t, err)
			assert.Equal(t, tc.wantErr, err.Error())
		})
	}
}

func TestTriggerPresetCLI_AutoReactDerivesByAnswerFromSuggestedAction(t *testing.T) {
	chatSchemas := make([]hubclient.TriggerPreset, 0, len(chat.Presets()))
	for _, p := range chat.Presets() {
		fields := make([]hubclient.TriggerPresetField, len(p.Fields))
		for i, f := range p.Fields {
			fields[i] = hubclient.TriggerPresetField{
				Name:     f.Name,
				Type:     f.Type,
				Enum:     f.Enum,
				Default:  f.Default,
				Required: f.Required,
				Help:     f.Help,
			}
		}
		chatSchemas = append(chatSchemas, hubclient.TriggerPreset{
			ID:          p.ID,
			Source:      p.Source,
			Version:     p.Version,
			Title:       p.Title,
			Description: p.Description,
			Fields:      fields,
			ActionKinds: p.ActionKinds,
		})
	}

	reactionsCases := []struct {
		reactions string
		wantMap   map[string]string
		wantLine  string
	}{
		{
			reactions: chat.ReactionsSetCore,
			wantMap: map[string]string{
				"ack":   "👍",
				"agree": "❤️",
				"humor": "😄",
			},
			wantLine: "Map:     ack=👍, agree=❤️, humor=😄",
		},
		{
			reactions: chat.ReactionsSetCoreCelebrate,
			wantMap: map[string]string{
				"ack":       "👍",
				"agree":     "❤️",
				"celebrate": "🎉",
				"humor":     "😄",
			},
			wantLine: "Map:     ack=👍, agree=❤️, celebrate=🎉, humor=😄",
		},
		{
			reactions: chat.ReactionsSetAll,
			wantMap: map[string]string{
				"ack":       "👍",
				"agree":     "❤️",
				"celebrate": "🎉",
				"humor":     "😄",
				"looking":   "👀",
			},
			wantLine: "Map:     ack=👍, agree=❤️, celebrate=🎉, humor=😄, looking=👀",
		},
	}

	for _, tc := range reactionsCases {
		for _, explicitAction := range []bool{false, true} {
			modeLabel := "omitted_action"
			if explicitAction {
				modeLabel = "explicit_action_react"
			}
			t.Run(tc.reactions+"_"+modeLabel, func(t *testing.T) {
				resetTriggerPresetFlags(t)

				var gotCreate hubclient.CreateTriggerRequest
				var createCalled bool

				withMockTriggerPresetHub(t, func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/trigger-presets":
						_ = json.NewEncoder(w).Encode(chatSchemas)
					case r.Method == http.MethodPost && r.URL.Path == "/api/v1/trigger-presets/compile":
						var req hubclient.CompileTriggerPresetRequest
						require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
						compiled, err := chat.CompilePreset(chat.CompilePresetRequest{
							Preset: req.Preset,
							Fields: req.Fields,
						})
						require.NoError(t, err)
						_ = json.NewEncoder(w).Encode(compiled)
					case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/triggers":
						createCalled = true
						require.NoError(t, json.NewDecoder(r.Body).Decode(&gotCreate))
						w.WriteHeader(http.StatusCreated)
						_ = json.NewEncoder(w).Encode(hubclient.Trigger{
							ID:     "tr-auto-react",
							Name:   gotCreate.Name,
							Source: gotCreate.Source,
							Match:  *gotCreate.Match,
							Action: gotCreate.Action,
							Status: "active",
						})
					default:
						http.NotFound(w, r)
					}
				}, hubsync.CredentialKindOAuth)

				triggerPresetApplyName = "auto-react-" + tc.reactions
				triggerPresetApplyFields = []string{"instance=fast-s1", "reactions=" + tc.reactions}
				if explicitAction {
					triggerPresetApplyAction = "react"
				}

				stdout := captureStdout(t, func() {
					require.NoError(t, runTriggerPresetApply(triggerPresetApplyCmd, []string{chat.PresetAutoReact}))
				})
				require.True(t, createCalled)
				assert.Equal(t, "chat", gotCreate.Source.Kind)
				assert.Equal(t, "react", gotCreate.Action.Type)
				assert.Empty(t, gotCreate.Action.Emoji)
				assert.Equal(t, tc.wantMap, gotCreate.Action.ByAnswer)
				assert.Contains(t, stdout, tc.wantLine)
			})
		}
	}

	t.Run("explicit_by_answer_overrides_verbatim", func(t *testing.T) {
		resetTriggerPresetFlags(t)

		var gotCreate hubclient.CreateTriggerRequest
		withMockTriggerPresetHub(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/trigger-presets":
				_ = json.NewEncoder(w).Encode(chatSchemas)
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/trigger-presets/compile":
				var req hubclient.CompileTriggerPresetRequest
				require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
				compiled, err := chat.CompilePreset(chat.CompilePresetRequest{
					Preset: req.Preset,
					Fields: req.Fields,
				})
				require.NoError(t, err)
				_ = json.NewEncoder(w).Encode(compiled)
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/triggers":
				require.NoError(t, json.NewDecoder(r.Body).Decode(&gotCreate))
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(hubclient.Trigger{
					ID:     "tr-override",
					Name:   gotCreate.Name,
					Source: gotCreate.Source,
					Match:  *gotCreate.Match,
					Action: gotCreate.Action,
					Status: "active",
				})
			default:
				http.NotFound(w, r)
			}
		}, hubsync.CredentialKindOAuth)

		triggerPresetApplyName = "auto-react-custom"
		triggerPresetApplyAction = "react"
		triggerPresetApplyFields = []string{"instance=fast-s1", "reactions=all"}
		triggerPresetApplyByAnswer = []string{"ack=🚀"}

		_ = captureStdout(t, func() {
			require.NoError(t, runTriggerPresetApply(triggerPresetApplyCmd, []string{chat.PresetAutoReact}))
		})
		assert.Equal(t, "react", gotCreate.Action.Type)
		assert.Empty(t, gotCreate.Action.Emoji)
		assert.Equal(t, map[string]string{"ack": "🚀"}, gotCreate.Action.ByAnswer, "explicit --by-answer must override verbatim without merging")
	})

	t.Run("explicit_emoji_does_not_add_by_answer", func(t *testing.T) {
		resetTriggerPresetFlags(t)

		var gotCreate hubclient.CreateTriggerRequest
		withMockTriggerPresetHub(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/trigger-presets":
				_ = json.NewEncoder(w).Encode(chatSchemas)
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/trigger-presets/compile":
				var req hubclient.CompileTriggerPresetRequest
				require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
				compiled, err := chat.CompilePreset(chat.CompilePresetRequest{
					Preset: req.Preset,
					Fields: req.Fields,
				})
				require.NoError(t, err)
				_ = json.NewEncoder(w).Encode(compiled)
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/triggers":
				require.NoError(t, json.NewDecoder(r.Body).Decode(&gotCreate))
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(hubclient.Trigger{
					ID:     "tr-emoji",
					Name:   gotCreate.Name,
					Source: gotCreate.Source,
					Match:  *gotCreate.Match,
					Action: gotCreate.Action,
					Status: "active",
				})
			default:
				http.NotFound(w, r)
			}
		}, hubsync.CredentialKindOAuth)

		triggerPresetApplyName = "auto-react-emoji"
		triggerPresetApplyAction = "react"
		triggerPresetApplyFields = []string{"instance=fast-s1"}
		triggerPresetApplyEmoji = "👀"

		_ = captureStdout(t, func() {
			require.NoError(t, runTriggerPresetApply(triggerPresetApplyCmd, []string{chat.PresetAutoReact}))
		})
		assert.Equal(t, "react", gotCreate.Action.Type)
		assert.Equal(t, "👀", gotCreate.Action.Emoji)
		assert.Empty(t, gotCreate.Action.ByAnswer, "explicit --emoji must not populate by_answer from suggestion")
	})

	t.Run("dry_run_prints_derived_by_answer_map", func(t *testing.T) {
		resetTriggerPresetFlags(t)

		var createCalled bool
		withMockTriggerPresetHub(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/trigger-presets":
				_ = json.NewEncoder(w).Encode(chatSchemas)
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/trigger-presets/compile":
				var req hubclient.CompileTriggerPresetRequest
				require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
				compiled, err := chat.CompilePreset(chat.CompilePresetRequest{
					Preset: req.Preset,
					Fields: req.Fields,
				})
				require.NoError(t, err)
				_ = json.NewEncoder(w).Encode(compiled)
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/triggers":
				createCalled = true
				w.WriteHeader(http.StatusCreated)
			default:
				http.NotFound(w, r)
			}
		}, hubsync.CredentialKindOAuth)

		triggerPresetApplyDryRun = true
		triggerPresetApplyFields = []string{"instance=fast-s1", "reactions=all"}

		dryOut := captureStdout(t, func() {
			require.NoError(t, runTriggerPresetApply(triggerPresetApplyCmd, []string{chat.PresetAutoReact}))
		})
		assert.False(t, createCalled)
		assert.Contains(t, dryOut, "Action:  react")
		assert.Contains(t, dryOut, "Map:     ack=👍, agree=❤️, celebrate=🎉, humor=😄, looking=👀")
	})

	t.Run("neither_flags_nor_suggestion_returns_unchanged_usage_error", func(t *testing.T) {
		cases := []struct {
			name      string
			suggested *hubclient.SuggestedTriggerAction
		}{
			{
				name:      "nil_suggested_action",
				suggested: nil,
			},
			{
				name:      "empty_react_suggested_action",
				suggested: &hubclient.SuggestedTriggerAction{Type: "react"},
			},
			{
				name:      "non_react_suggested_action",
				suggested: &hubclient.SuggestedTriggerAction{Type: "message", Message: "hi"},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				resetTriggerPresetFlags(t)

				var createCalled bool
				withMockTriggerPresetHub(t, func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/trigger-presets":
						_ = json.NewEncoder(w).Encode(chatSchemas)
					case r.Method == http.MethodPost && r.URL.Path == "/api/v1/trigger-presets/compile":
						_ = json.NewEncoder(w).Encode(hubclient.CompiledTriggerPreset{
							Match: hubclient.CompiledTriggerMatch{
								Types: []string{"chat.message.text"},
							},
							Subject: hubclient.CompiledTriggerSubject{Mode: "reuse"},
							Form: hubclient.CompiledTriggerForm{
								Preset:  chat.PresetContentRouter,
								Version: 1,
								Fields:  map[string]any{"pattern": "hello"},
							},
							SuggestedAction: tc.suggested,
						})
					case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/triggers":
						createCalled = true
						w.WriteHeader(http.StatusCreated)
					default:
						http.NotFound(w, r)
					}
				}, hubsync.CredentialKindOAuth)

				triggerPresetApplyName = "no-react-suggestion"
				triggerPresetApplyAction = "react"
				triggerPresetApplyFields = []string{"pattern=hello"}

				err := runTriggerPresetApply(triggerPresetApplyCmd, []string{chat.PresetContentRouter})
				require.Error(t, err)
				assert.Equal(t, "--emoji or --by-answer is required for --action react", err.Error())
				assert.False(t, createCalled)
			})
		}
	})
}

func TestTriggerPresetCLI_EnableChatSource(t *testing.T) {
	chatSchemas := make([]hubclient.TriggerPreset, 0, len(chat.Presets()))
	for _, p := range chat.Presets() {
		fields := make([]hubclient.TriggerPresetField, len(p.Fields))
		for i, f := range p.Fields {
			fields[i] = hubclient.TriggerPresetField{
				Name:     f.Name,
				Type:     f.Type,
				Enum:     f.Enum,
				Default:  f.Default,
				Required: f.Required,
				Help:     f.Help,
			}
		}
		chatSchemas = append(chatSchemas, hubclient.TriggerPreset{
			ID:          p.ID,
			Source:      p.Source,
			Version:     p.Version,
			Title:       p.Title,
			Description: p.Description,
			Fields:      fields,
			ActionKinds: p.ActionKinds,
		})
	}

	kindCases := []struct {
		name        string
		fields      []string
		wantPutBody map[string]any
		wantResp    hubclient.ChatTriggerSources
		wantWarning string
		wantNoWarn  string
		wantHint    bool
	}{
		{
			name:        "group",
			fields:      []string{"instance=fast-s1", "conversation_kind=group"},
			wantPutBody: map[string]any{"group": true},
			wantResp:    hubclient.ChatTriggerSources{Group: true, Direct: false, DirectActive: false},
			wantWarning: chatEnableGroupWarning,
			wantNoWarn:  chatEnableDirectWarning,
			wantHint:    false,
		},
		{
			name:        "direct",
			fields:      []string{"instance=fast-s1", "conversation_kind=direct"},
			wantPutBody: map[string]any{"direct": true},
			wantResp:    hubclient.ChatTriggerSources{Group: false, Direct: true, DirectActive: true},
			wantWarning: chatEnableDirectWarning,
			wantNoWarn:  chatEnableGroupWarning,
			wantHint:    false,
		},
		{
			name:        "any",
			fields:      []string{"instance=fast-s1", "conversation_kind=any"},
			wantPutBody: map[string]any{"group": true},
			wantResp:    hubclient.ChatTriggerSources{Group: true, Direct: false, DirectActive: false},
			wantWarning: chatEnableGroupWarning,
			wantNoWarn:  chatEnableDirectWarning,
			wantHint:    true,
		},
		{
			name:        "omitted",
			fields:      []string{"instance=fast-s1"},
			wantPutBody: map[string]any{"group": true},
			wantResp:    hubclient.ChatTriggerSources{Group: true, Direct: false, DirectActive: false},
			wantWarning: chatEnableGroupWarning,
			wantNoWarn:  chatEnableDirectWarning,
			wantHint:    true,
		},
	}

	for _, tc := range kindCases {
		t.Run(tc.name, func(t *testing.T) {
			resetTriggerPresetFlags(t)
			t.Setenv("SCION_CLI_MODE", "human")

			var callOrder []string
			var gotPutBody map[string]any

			withMockTriggerPresetHub(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/trigger-presets":
					callOrder = append(callOrder, "GET /trigger-presets")
					_ = json.NewEncoder(w).Encode(chatSchemas)
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/trigger-presets/compile":
					callOrder = append(callOrder, "POST /trigger-presets/compile")
					var req hubclient.CompileTriggerPresetRequest
					require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
					compiled, err := chat.CompilePreset(chat.CompilePresetRequest{
						Preset: req.Preset,
						Fields: req.Fields,
					})
					require.NoError(t, err)
					_ = json.NewEncoder(w).Encode(compiled)
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/triggers":
					callOrder = append(callOrder, "POST /triggers")
					var createReq hubclient.CreateTriggerRequest
					require.NoError(t, json.NewDecoder(r.Body).Decode(&createReq))
					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(hubclient.Trigger{
						ID:     "tr-chat-1",
						Name:   createReq.Name,
						Source: createReq.Source,
						Match:  *createReq.Match,
						Action: createReq.Action,
						Status: "active",
					})
				case r.Method == http.MethodPut && r.URL.Path == "/api/v1/projects/proj-1/trigger-sources/chat":
					callOrder = append(callOrder, "PUT /trigger-sources/chat")
					require.NoError(t, json.NewDecoder(r.Body).Decode(&gotPutBody))
					_ = json.NewEncoder(w).Encode(tc.wantResp)
				default:
					http.NotFound(w, r)
				}
			}, hubsync.CredentialKindOAuth)

			triggerPresetApplyName = "auto-react-" + tc.name
			triggerPresetApplyFields = tc.fields
			triggerPresetApplyEnableChatSource = true

			stdout := captureStdout(t, func() {
				require.NoError(t, runTriggerPresetApply(triggerPresetApplyCmd, []string{chat.PresetAutoReact}))
			})

			assert.Equal(t, []string{
				"GET /trigger-presets",
				"POST /trigger-presets/compile",
				"POST /triggers",
				"PUT /trigger-sources/chat",
			}, callOrder, "trigger create must happen before PutChatSources")
			assert.Equal(t, tc.wantPutBody, gotPutBody)
			assert.Contains(t, stdout, tc.wantWarning)
			assert.NotContains(t, stdout, tc.wantNoWarn)
			if tc.wantHint {
				assert.Contains(t, stdout, "scion trigger chat enable --direct")
				assert.Contains(t, stdout, "hub.chat_triggers_direct")
			} else {
				assert.NotContains(t, stdout, "scion trigger chat enable --direct")
			}
		})
	}

	t.Run("put_failure_after_create_reports_trigger_created_and_manual_enable", func(t *testing.T) {
		failCases := []struct {
			name        string
			convKind    string
			statusCode  int
			serverMsg   string
			wantCmdHint string
		}{
			{
				name:        "group_forbidden",
				convKind:    "group",
				statusCode:  http.StatusForbidden,
				serverMsg:   "missing permission trigger.chat_manage",
				wantCmdHint: "scion trigger chat enable --group",
			},
			{
				name:        "direct_experiment_off_400_verbatim",
				convKind:    "direct",
				statusCode:  http.StatusBadRequest,
				serverMsg:   "Direct chat triggers require the hub.chat_triggers_direct experiment to be enabled",
				wantCmdHint: "scion trigger chat enable --direct",
			},
		}

		for _, tc := range failCases {
			t.Run(tc.name, func(t *testing.T) {
				resetTriggerPresetFlags(t)
				t.Setenv("SCION_CLI_MODE", "human")

				var callOrder []string
				withMockTriggerPresetHub(t, func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/trigger-presets":
						_ = json.NewEncoder(w).Encode(chatSchemas)
					case r.Method == http.MethodPost && r.URL.Path == "/api/v1/trigger-presets/compile":
						var req hubclient.CompileTriggerPresetRequest
						require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
						compiled, err := chat.CompilePreset(chat.CompilePresetRequest{
							Preset: req.Preset,
							Fields: req.Fields,
						})
						require.NoError(t, err)
						_ = json.NewEncoder(w).Encode(compiled)
					case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/triggers":
						callOrder = append(callOrder, "POST /triggers")
						var createReq hubclient.CreateTriggerRequest
						require.NoError(t, json.NewDecoder(r.Body).Decode(&createReq))
						w.WriteHeader(http.StatusCreated)
						_ = json.NewEncoder(w).Encode(hubclient.Trigger{
							ID:     "tr-created-99",
							Name:   createReq.Name,
							Source: createReq.Source,
							Match:  *createReq.Match,
							Action: createReq.Action,
							Status: "active",
						})
					case r.Method == http.MethodPut && r.URL.Path == "/api/v1/projects/proj-1/trigger-sources/chat":
						callOrder = append(callOrder, "PUT /trigger-sources/chat")
						w.WriteHeader(tc.statusCode)
						_ = json.NewEncoder(w).Encode(map[string]any{
							"error": map[string]any{
								"code":    "validation_error",
								"message": tc.serverMsg,
							},
						})
					default:
						http.NotFound(w, r)
					}
				}, hubsync.CredentialKindOAuth)

				triggerPresetApplyName = "auto-react-fail"
				triggerPresetApplyFields = []string{"instance=fast-s1", "conversation_kind=" + tc.convKind}
				triggerPresetApplyEnableChatSource = true

				err := runTriggerPresetApply(triggerPresetApplyCmd, []string{chat.PresetAutoReact})
				require.Error(t, err)
				assert.Equal(t, []string{"POST /triggers", "PUT /trigger-sources/chat"}, callOrder)
				assert.Contains(t, err.Error(), "was created")
				assert.Contains(t, err.Error(), "tr-created-99")
				assert.Contains(t, err.Error(), "was not enabled")
				assert.Contains(t, err.Error(), tc.serverMsg)
				assert.Contains(t, err.Error(), tc.wantCmdHint)
			})
		}
	})

	t.Run("agent_mode_refused_before_any_network_call", func(t *testing.T) {
		resetTriggerPresetFlags(t)
		t.Setenv("SCION_CLI_MODE", "agent")

		var requests int
		withMockTriggerPresetHub(t, func(w http.ResponseWriter, r *http.Request) {
			requests++
			http.Error(w, "unexpected network call", http.StatusInternalServerError)
		}, hubsync.CredentialKindOAuth)

		triggerPresetApplyName = "agent-attempt"
		triggerPresetApplyFields = []string{"instance=fast-s1"}
		triggerPresetApplyEnableChatSource = true

		err := runTriggerPresetApply(triggerPresetApplyCmd, []string{chat.PresetAutoReact})
		require.Error(t, err)
		assert.Equal(t, 0, requests, "agent-mode refusal must occur before any network call")
		assert.Contains(t, err.Error(), "agent mode")
		assert.Contains(t, err.Error(), "scion trigger chat enable")
	})

	t.Run("non_chat_preset_refused_before_any_network_call", func(t *testing.T) {
		resetTriggerPresetFlags(t)
		t.Setenv("SCION_CLI_MODE", "human")

		var requests int
		withMockTriggerPresetHub(t, func(w http.ResponseWriter, r *http.Request) {
			requests++
			http.Error(w, "unexpected network call", http.StatusInternalServerError)
		}, hubsync.CredentialKindOAuth)

		triggerPresetApplyName = "gh-cmd"
		triggerPresetApplyAgent = "lead"
		triggerPresetApplyMessage = "Handle command"
		triggerPresetApplyFields = []string{"command=review"}
		triggerPresetApplyEnableChatSource = true

		err := runTriggerPresetApply(triggerPresetApplyCmd, []string{"github.command"})
		require.Error(t, err)
		assert.Equal(t, 0, requests, "non-chat preset refusal must occur before any network call")
		assert.Contains(t, err.Error(), "only valid for chat presets")
	})

	t.Run("default_off_never_calls_put_chat_sources", func(t *testing.T) {
		resetTriggerPresetFlags(t)
		t.Setenv("SCION_CLI_MODE", "human")

		var putCount int
		withMockTriggerPresetHub(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/trigger-presets":
				_ = json.NewEncoder(w).Encode(chatSchemas)
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/trigger-presets/compile":
				var req hubclient.CompileTriggerPresetRequest
				require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
				compiled, err := chat.CompilePreset(chat.CompilePresetRequest{
					Preset: req.Preset,
					Fields: req.Fields,
				})
				require.NoError(t, err)
				_ = json.NewEncoder(w).Encode(compiled)
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/triggers":
				var createReq hubclient.CreateTriggerRequest
				require.NoError(t, json.NewDecoder(r.Body).Decode(&createReq))
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(hubclient.Trigger{
					ID:     "tr-default-off",
					Name:   createReq.Name,
					Source: createReq.Source,
					Match:  *createReq.Match,
					Action: createReq.Action,
					Status: "active",
				})
			case r.Method == http.MethodPut && r.URL.Path == "/api/v1/projects/proj-1/trigger-sources/chat":
				putCount++
				w.WriteHeader(http.StatusOK)
			default:
				http.NotFound(w, r)
			}
		}, hubsync.CredentialKindOAuth)

		triggerPresetApplyName = "auto-react-default-off"
		triggerPresetApplyFields = []string{"instance=fast-s1", "conversation_kind=group"}
		// triggerPresetApplyEnableChatSource omitted (default false)

		stdout := captureStdout(t, func() {
			require.NoError(t, runTriggerPresetApply(triggerPresetApplyCmd, []string{chat.PresetAutoReact}))
		})
		assert.Equal(t, 0, putCount, "PutChatSources must never be called when --enable-chat-source is omitted")
		assert.NotContains(t, stdout, chatEnableGroupWarning)
	})

	t.Run("auto_react_ergonomic_instance_discovery_hints_and_experiment_names", func(t *testing.T) {
		t.Run("compile_missing_instance_includes_discovery_hint", func(t *testing.T) {
			resetTriggerPresetFlags(t)
			t.Setenv("SCION_CLI_MODE", "human")

			withMockTriggerPresetHub(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/trigger-presets":
					_ = json.NewEncoder(w).Encode(chatSchemas)
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/trigger-presets/compile":
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"error": map[string]any{
							"code":    "validation_error",
							"message": "preset field validation failed",
							"details": map[string]any{
								"fields": []map[string]any{
									{"field": "instance", "code": "binding_required", "message": "instance or pool is required"},
								},
							},
						},
					})
				default:
					http.NotFound(w, r)
				}
			}, hubsync.CredentialKindOAuth)

			triggerPresetApplyName = "missing-inst"
			err := runTriggerPresetApply(triggerPresetApplyCmd, []string{chat.PresetAutoReact})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "scion system-one instances")
			assert.Contains(t, err.Error(), "scion admin system-one instance list")
		})

		t.Run("create_invalid_rule_system_one_binding_includes_discovery_hint", func(t *testing.T) {
			resetTriggerPresetFlags(t)
			t.Setenv("SCION_CLI_MODE", "human")

			withMockTriggerPresetHub(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/trigger-presets":
					_ = json.NewEncoder(w).Encode(chatSchemas)
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/trigger-presets/compile":
					var req hubclient.CompileTriggerPresetRequest
					require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
					compiled, err := chat.CompilePreset(chat.CompilePresetRequest{
						Preset: req.Preset,
						Fields: req.Fields,
					})
					require.NoError(t, err)
					_ = json.NewEncoder(w).Encode(compiled)
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/triggers":
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"error": map[string]any{
							"code":    "invalid_rule",
							"message": "invalid system_one rule [element 1]: instance \"nope\" is not found or disabled",
							"details": map[string]any{
								"field":    "match",
								"element":  1,
								"kind":     "system_one",
								"category": "binding",
								"dialect":  "system_one",
								"message":  "instance \"nope\" is not found or disabled",
								"elements": []map[string]any{
									{
										"element":  1,
										"category": "binding",
										"dialect":  "system_one",
										"message":  "instance \"nope\" is not found or disabled",
									},
								},
							},
						},
					})
				default:
					http.NotFound(w, r)
				}
			}, hubsync.CredentialKindOAuth)

			triggerPresetApplyName = "unknown-inst"
			triggerPresetApplyFields = []string{"instance=nope"}
			err := runTriggerPresetApply(triggerPresetApplyCmd, []string{chat.PresetAutoReact})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "scion system-one instances")
			assert.Contains(t, err.Error(), "scion admin system-one instance list")
		})

		t.Run("non_matching_code_with_instance_text_does_not_fire_hint", func(t *testing.T) {
			resetTriggerPresetFlags(t)
			t.Setenv("SCION_CLI_MODE", "human")

			withMockTriggerPresetHub(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/trigger-presets":
					_ = json.NewEncoder(w).Encode(chatSchemas)
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/trigger-presets/compile":
					var req hubclient.CompileTriggerPresetRequest
					require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
					compiled, err := chat.CompilePreset(chat.CompilePresetRequest{
						Preset: req.Preset,
						Fields: req.Fields,
					})
					require.NoError(t, err)
					_ = json.NewEncoder(w).Encode(compiled)
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/triggers":
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"error": map[string]any{
							"code":    "invalid_rule",
							"message": "unknown System One instance \"nope\" (pool / no_usable_instance / binding_required)",
						},
					})
				default:
					http.NotFound(w, r)
				}
			}, hubsync.CredentialKindOAuth)

			triggerPresetApplyName = "unknown-inst-invalid-rule"
			triggerPresetApplyFields = []string{"instance=nope"}
			err := runTriggerPresetApply(triggerPresetApplyCmd, []string{chat.PresetAutoReact})
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "scion system-one instances")
			assert.NotContains(t, err.Error(), "scion admin system-one instance list")
		})

		t.Run("experiment_off_surfaces_exact_experiment_name", func(t *testing.T) {
			resetTriggerPresetFlags(t)
			t.Setenv("SCION_CLI_MODE", "human")

			withMockTriggerPresetHub(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/trigger-presets":
					_ = json.NewEncoder(w).Encode(chatSchemas)
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/trigger-presets/compile":
					w.WriteHeader(http.StatusForbidden)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"error": map[string]any{
							"code":    "experiment_disabled",
							"message": "chat triggers require hub.chat_triggers",
						},
					})
				default:
					http.NotFound(w, r)
				}
			}, hubsync.CredentialKindOAuth)

			triggerPresetApplyName = "exp-off"
			triggerPresetApplyFields = []string{"instance=fast-s1"}
			err := runTriggerPresetApply(triggerPresetApplyCmd, []string{chat.PresetAutoReact})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "hub.chat_triggers")
			assert.NotContains(t, err.Error(), "scion system-one instances")
		})
	})
}

func TestTriggerPresetCLI_ActionDerivationGuards(t *testing.T) {
	chatSchemas := make([]hubclient.TriggerPreset, 0, len(chat.Presets()))
	for _, p := range chat.Presets() {
		fields := make([]hubclient.TriggerPresetField, len(p.Fields))
		for i, f := range p.Fields {
			fields[i] = hubclient.TriggerPresetField{
				Name:     f.Name,
				Type:     f.Type,
				Enum:     f.Enum,
				Default:  f.Default,
				Required: f.Required,
				Help:     f.Help,
			}
		}
		chatSchemas = append(chatSchemas, hubclient.TriggerPreset{
			ID:          p.ID,
			Source:      p.Source,
			Version:     p.Version,
			Title:       p.Title,
			Description: p.Description,
			Fields:      fields,
			ActionKinds: p.ActionKinds,
		})
	}

	t.Run("explicit_action_message_against_react_preset_does_not_derive_react", func(t *testing.T) {
		resetTriggerPresetFlags(t)
		t.Setenv("SCION_CLI_MODE", "human")
		actionFlag := triggerPresetApplyCmd.Flags().Lookup("action")
		require.NotNil(t, actionFlag)
		origChanged := actionFlag.Changed
		actionFlag.Changed = true
		t.Cleanup(func() { actionFlag.Changed = origChanged })

		var gotCreate hubclient.CreateTriggerRequest
		var createCalled bool
		withMockTriggerPresetHub(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/trigger-presets":
				_ = json.NewEncoder(w).Encode(chatSchemas)
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/trigger-presets/compile":
				var req hubclient.CompileTriggerPresetRequest
				require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
				compiled, err := chat.CompilePreset(chat.CompilePresetRequest{
					Preset: req.Preset,
					Fields: req.Fields,
				})
				require.NoError(t, err)
				_ = json.NewEncoder(w).Encode(compiled)
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/triggers":
				createCalled = true
				require.NoError(t, json.NewDecoder(r.Body).Decode(&gotCreate))
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(hubclient.Trigger{
					ID:     "tr-msg-on-react-preset",
					Name:   gotCreate.Name,
					Source: gotCreate.Source,
					Match:  *gotCreate.Match,
					Action: gotCreate.Action,
					Status: "active",
				})
			default:
				http.NotFound(w, r)
			}
		}, hubsync.CredentialKindOAuth)

		triggerPresetApplyName = "explicit-msg"
		triggerPresetApplyAction = "message"
		triggerPresetApplyAgent = "lead"
		triggerPresetApplyMessage = "Handle matched chat message"
		triggerPresetApplyFields = []string{"instance=fast-s1"}

		_ = captureStdout(t, func() {
			require.NoError(t, runTriggerPresetApply(triggerPresetApplyCmd, []string{chat.PresetAutoReact}))
		})
		require.True(t, createCalled)
		assert.Equal(t, "message", gotCreate.Action.Type)
		assert.Equal(t, "lead", gotCreate.Action.AgentName)
		assert.Equal(t, "Handle matched chat message", gotCreate.Action.Message)
		assert.Empty(t, gotCreate.Action.ByAnswer, "explicit --action message must not derive by_answer")
		assert.Empty(t, gotCreate.Action.Emoji, "explicit --action message must not derive emoji")
	})

	t.Run("omitted_action_with_message_flags_against_react_preset_stays_message", func(t *testing.T) {
		resetTriggerPresetFlags(t)
		t.Setenv("SCION_CLI_MODE", "human")

		var gotCreate hubclient.CreateTriggerRequest
		var createCalled bool
		withMockTriggerPresetHub(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/trigger-presets":
				_ = json.NewEncoder(w).Encode(chatSchemas)
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/trigger-presets/compile":
				var req hubclient.CompileTriggerPresetRequest
				require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
				compiled, err := chat.CompilePreset(chat.CompilePresetRequest{
					Preset: req.Preset,
					Fields: req.Fields,
				})
				require.NoError(t, err)
				_ = json.NewEncoder(w).Encode(compiled)
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/triggers":
				createCalled = true
				require.NoError(t, json.NewDecoder(r.Body).Decode(&gotCreate))
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(hubclient.Trigger{
					ID:     "tr-implicit-msg",
					Name:   gotCreate.Name,
					Source: gotCreate.Source,
					Match:  *gotCreate.Match,
					Action: gotCreate.Action,
					Status: "active",
				})
			default:
				http.NotFound(w, r)
			}
		}, hubsync.CredentialKindOAuth)

		triggerPresetApplyName = "implicit-msg-flags"
		triggerPresetApplyAgent = "lead"
		triggerPresetApplyMessage = "Notify lead directly"
		triggerPresetApplyFields = []string{"instance=fast-s1"}

		_ = captureStdout(t, func() {
			require.NoError(t, runTriggerPresetApply(triggerPresetApplyCmd, []string{chat.PresetAutoReact}))
		})
		require.True(t, createCalled)
		assert.Equal(t, "message", gotCreate.Action.Type)
		assert.Equal(t, "lead", gotCreate.Action.AgentName)
		assert.Empty(t, gotCreate.Action.ByAnswer)
		assert.Empty(t, gotCreate.Action.Emoji)
	})

	t.Run("omitted_action_against_non_react_preset_preserves_usage_errors", func(t *testing.T) {
		cases := []struct {
			name    string
			emoji   string
			wantErr string
		}{
			{
				name:    "missing_agent_returns_agent_is_required",
				wantErr: "--agent is required",
			},
			{
				name:    "emoji_returns_cannot_be_used_with_action_message",
				emoji:   "👍",
				wantErr: "--emoji cannot be used with --action message",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				resetTriggerPresetFlags(t)
				t.Setenv("SCION_CLI_MODE", "human")

				var createCalled bool
				withMockTriggerPresetHub(t, func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/trigger-presets":
						_ = json.NewEncoder(w).Encode(chatSchemas)
					case r.Method == http.MethodPost && r.URL.Path == "/api/v1/trigger-presets/compile":
						var req hubclient.CompileTriggerPresetRequest
						require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
						compiled, err := chat.CompilePreset(chat.CompilePresetRequest{
							Preset: req.Preset,
							Fields: req.Fields,
						})
						require.NoError(t, err)
						_ = json.NewEncoder(w).Encode(compiled)
					case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/triggers":
						createCalled = true
						w.WriteHeader(http.StatusCreated)
					default:
						http.NotFound(w, r)
					}
				}, hubsync.CredentialKindOAuth)

				triggerPresetApplyName = "non-react-omitted"
				triggerPresetApplyFields = []string{"pattern=deploy"}
				triggerPresetApplyEmoji = tc.emoji

				err := runTriggerPresetApply(triggerPresetApplyCmd, []string{chat.PresetContentRouter})
				require.Error(t, err)
				assert.Equal(t, tc.wantErr, err.Error())
				assert.False(t, createCalled)
			})
		}
	})
}

func TestMaybeAddAutoReactInstanceHint_CodeKeyed(t *testing.T) {
	for _, code := range []string{"binding_required", "binding_conflict"} {
		t.Run("compile_field_detail_code_"+code, func(t *testing.T) {
			apiErr := &apiclient.APIError{
				StatusCode: http.StatusBadRequest,
				Code:       "validation_error",
				Message:    "preset field validation failed",
				Details: map[string]any{
					"fields": []any{
						map[string]any{
							"field":   "x",
							"code":    code,
							"message": "opaque field failure",
						},
					},
				},
			}
			got := maybeAddAutoReactInstanceHint(fmt.Errorf("wrapped: %w", apiErr))
			require.Error(t, got)
			assert.Contains(t, got.Error(), chatAutoReactDiscoveryHint)
		})
	}

	t.Run("create_invalid_rule_binding_system_one_fires", func(t *testing.T) {
		apiErr := &apiclient.APIError{
			StatusCode: http.StatusBadRequest,
			Code:       "invalid_rule",
			Message:    "opaque create failure",
			Details: map[string]any{
				"category": "binding",
				"dialect":  "system_one",
			},
		}
		got := maybeAddAutoReactInstanceHint(fmt.Errorf("wrapped: %w", apiErr))
		require.Error(t, got)
		assert.Contains(t, got.Error(), chatAutoReactDiscoveryHint)
	})

	t.Run("idempotent_when_hint_already_present", func(t *testing.T) {
		apiErr := &apiclient.APIError{
			StatusCode: http.StatusBadRequest,
			Code:       "invalid_rule",
			Message:    "opaque create failure",
			Details: map[string]any{
				"category": "binding",
				"dialect":  "system_one",
			},
		}
		first := maybeAddAutoReactInstanceHint(apiErr)
		require.Error(t, first)
		assert.Equal(t, 1, strings.Count(first.Error(), chatAutoReactDiscoveryHint))

		second := maybeAddAutoReactInstanceHint(first)
		assert.Equal(t, first, second)
		assert.Equal(t, 1, strings.Count(second.Error(), chatAutoReactDiscoveryHint))

		preHinted := &apiclient.APIError{
			StatusCode: http.StatusBadRequest,
			Code:       "invalid_rule",
			Message:    "failure\n" + chatAutoReactDiscoveryHint,
			Details: map[string]any{
				"category": "binding",
				"dialect":  "system_one",
			},
		}
		gotPre := maybeAddAutoReactInstanceHint(preHinted)
		assert.Equal(t, preHinted, gotPre)
		assert.Equal(t, 1, strings.Count(gotPre.Error(), chatAutoReactDiscoveryHint))
	})

	t.Run("nil_returns_nil", func(t *testing.T) {
		assert.NoError(t, maybeAddAutoReactInstanceHint(nil))
	})

	t.Run("non_api_error_with_instance_text_does_not_fire", func(t *testing.T) {
		err := fmt.Errorf("unknown instance or pool (binding_required / no_usable_instance)")
		got := maybeAddAutoReactInstanceHint(err)
		assert.Equal(t, err, got)
		assert.NotContains(t, got.Error(), chatAutoReactDiscoveryHint)
	})

	t.Run("non_matching_api_code_or_details_does_not_fire", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			err  *apiclient.APIError
		}{
			{
				name: "unknown_instance_top_level_code_removed",
				err: &apiclient.APIError{
					StatusCode: http.StatusUnprocessableEntity,
					Code:       "unknown_instance",
					Message:    "System One instance \"nope\" does not exist",
				},
			},
			{
				name: "unknown_instance_field_detail_code_removed",
				err: &apiclient.APIError{
					StatusCode: http.StatusBadRequest,
					Code:       "validation_error",
					Message:    "preset field validation failed",
					Details: map[string]any{
						"fields": []any{
							map[string]any{
								"field":   "instance",
								"code":    "unknown_instance",
								"message": "unknown instance",
							},
						},
					},
				},
			},
			{
				name: "invalid_rule_with_instance_text_and_no_details",
				err: &apiclient.APIError{
					StatusCode: http.StatusBadRequest,
					Code:       "invalid_rule",
					Message:    "unknown System One instance \"nope\" in pool",
				},
			},
			{
				name: "invalid_rule_different_category",
				err: &apiclient.APIError{
					StatusCode: http.StatusBadRequest,
					Code:       "invalid_rule",
					Message:    "syntax error",
					Details: map[string]any{
						"category": "syntax",
						"dialect":  "system_one",
					},
				},
			},
			{
				name: "invalid_rule_missing_category",
				err: &apiclient.APIError{
					StatusCode: http.StatusBadRequest,
					Code:       "invalid_rule",
					Message:    "missing category",
					Details: map[string]any{
						"dialect": "system_one",
					},
				},
			},
			{
				name: "invalid_rule_different_dialect",
				err: &apiclient.APIError{
					StatusCode: http.StatusBadRequest,
					Code:       "invalid_rule",
					Message:    "cel binding failure",
					Details: map[string]any{
						"category": "binding",
						"dialect":  "cel",
					},
				},
			},
			{
				name: "invalid_rule_missing_dialect",
				err: &apiclient.APIError{
					StatusCode: http.StatusBadRequest,
					Code:       "invalid_rule",
					Message:    "binding failure without dialect",
					Details: map[string]any{
						"category": "binding",
					},
				},
			},
			{
				name: "invalid_rule_non_string_category",
				err: &apiclient.APIError{
					StatusCode: http.StatusBadRequest,
					Code:       "invalid_rule",
					Message:    "non-string category",
					Details: map[string]any{
						"category": 42,
						"dialect":  "system_one",
					},
				},
			},
			{
				name: "invalid_rule_non_string_dialect",
				err: &apiclient.APIError{
					StatusCode: http.StatusBadRequest,
					Code:       "invalid_rule",
					Message:    "non-string dialect",
					Details: map[string]any{
						"category": "binding",
						"dialect":  []string{"system_one"},
					},
				},
			},
			{
				name: "different_code_with_binding_and_system_one_details",
				err: &apiclient.APIError{
					StatusCode: http.StatusBadRequest,
					Code:       "validation_error",
					Message:    "wrong top-level code",
					Details: map[string]any{
						"category": "binding",
						"dialect":  "system_one",
					},
				},
			},
			{
				name: "no_usable_instance_not_in_allowed_set",
				err: &apiclient.APIError{
					StatusCode: http.StatusBadRequest,
					Code:       "no_usable_instance",
					Message:    "no usable instance",
				},
			},
			{
				name: "validation_error_with_non_matching_field_code_and_instance_text",
				err: &apiclient.APIError{
					StatusCode: http.StatusBadRequest,
					Code:       "validation_error",
					Message:    "preset field validation failed",
					Details: map[string]any{
						"fields": []any{
							map[string]any{
								"field":   "instance",
								"code":    "invalid_value",
								"message": "instance name contains invalid characters",
							},
						},
					},
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := maybeAddAutoReactInstanceHint(tc.err)
				assert.Equal(t, tc.err, got)
				assert.NotContains(t, got.Error(), chatAutoReactDiscoveryHint)
			})
		}
	})
}

func TestTriggerPresetCLI_AutoReactHintNonAutoReactPresetSkipped(t *testing.T) {
	chatSchemas := make([]hubclient.TriggerPreset, 0, len(chat.Presets()))
	for _, p := range chat.Presets() {
		fields := make([]hubclient.TriggerPresetField, len(p.Fields))
		for i, f := range p.Fields {
			fields[i] = hubclient.TriggerPresetField{
				Name:     f.Name,
				Type:     f.Type,
				Enum:     f.Enum,
				Default:  f.Default,
				Required: f.Required,
				Help:     f.Help,
			}
		}
		chatSchemas = append(chatSchemas, hubclient.TriggerPreset{
			ID:          p.ID,
			Source:      p.Source,
			Version:     p.Version,
			Title:       p.Title,
			Description: p.Description,
			Fields:      fields,
			ActionKinds: p.ActionKinds,
		})
	}

	t.Run("compile_path_non_auto_react_no_hint", func(t *testing.T) {
		resetTriggerPresetFlags(t)
		t.Setenv("SCION_CLI_MODE", "human")

		withMockTriggerPresetHub(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/trigger-presets":
				_ = json.NewEncoder(w).Encode(chatSchemas)
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/trigger-presets/compile":
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]any{
						"code":    "validation_error",
						"message": "preset field validation failed",
						"details": map[string]any{
							"fields": []map[string]any{
								{"field": "instance", "code": "binding_required", "message": "instance or pool is required"},
							},
						},
					},
				})
			default:
				http.NotFound(w, r)
			}
		}, hubsync.CredentialKindOAuth)

		triggerPresetApplyName = "router-compile-err"
		triggerPresetApplyAgent = "lead"
		triggerPresetApplyMessage = "route"
		triggerPresetApplyFields = []string{"pattern=deploy"}

		err := runTriggerPresetApply(triggerPresetApplyCmd, []string{chat.PresetContentRouter})
		require.Error(t, err)
		assert.NotContains(t, err.Error(), chatAutoReactDiscoveryHint)
	})

	t.Run("create_path_non_auto_react_no_hint", func(t *testing.T) {
		resetTriggerPresetFlags(t)
		t.Setenv("SCION_CLI_MODE", "human")

		withMockTriggerPresetHub(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/trigger-presets":
				_ = json.NewEncoder(w).Encode(chatSchemas)
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/trigger-presets/compile":
				var req hubclient.CompileTriggerPresetRequest
				require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
				compiled, err := chat.CompilePreset(chat.CompilePresetRequest{
					Preset: req.Preset,
					Fields: req.Fields,
				})
				require.NoError(t, err)
				_ = json.NewEncoder(w).Encode(compiled)
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/triggers":
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]any{
						"code":    "invalid_rule",
						"message": "invalid system_one rule [element 1]: instance \"nope\" is not found or disabled",
						"details": map[string]any{
							"field":    "match",
							"element":  1,
							"kind":     "system_one",
							"category": "binding",
							"dialect":  "system_one",
							"message":  "instance \"nope\" is not found or disabled",
						},
					},
				})
			default:
				http.NotFound(w, r)
			}
		}, hubsync.CredentialKindOAuth)

		triggerPresetApplyName = "router-create-err"
		triggerPresetApplyAgent = "lead"
		triggerPresetApplyMessage = "route"
		triggerPresetApplyFields = []string{"pattern=deploy"}

		err := runTriggerPresetApply(triggerPresetApplyCmd, []string{chat.PresetContentRouter})
		require.Error(t, err)
		assert.NotContains(t, err.Error(), chatAutoReactDiscoveryHint)
	})
}

func TestTriggerPresetCLI_EnableChatSourceNotEnabledNotice(t *testing.T) {
	chatSchemas := make([]hubclient.TriggerPreset, 0, len(chat.Presets()))
	for _, p := range chat.Presets() {
		fields := make([]hubclient.TriggerPresetField, len(p.Fields))
		for i, f := range p.Fields {
			fields[i] = hubclient.TriggerPresetField{
				Name:     f.Name,
				Type:     f.Type,
				Enum:     f.Enum,
				Default:  f.Default,
				Required: f.Required,
				Help:     f.Help,
			}
		}
		chatSchemas = append(chatSchemas, hubclient.TriggerPreset{
			ID:          p.ID,
			Source:      p.Source,
			Version:     p.Version,
			Title:       p.Title,
			Description: p.Description,
			Fields:      fields,
			ActionKinds: p.ActionKinds,
		})
	}

	convCases := []struct {
		name      string
		convKind  string
		manualCmd string
	}{
		{name: "group", convKind: "group", manualCmd: "scion trigger chat enable --group"},
		{name: "direct", convKind: "direct", manualCmd: "scion trigger chat enable --direct"},
		{name: "any", convKind: "any", manualCmd: "scion trigger chat enable --group"},
	}

	t.Run("dry_run", func(t *testing.T) {
		for _, tc := range convCases {
			t.Run(tc.name, func(t *testing.T) {
				runOnce := func(enableFlag, jsonOut bool) (string, int) {
					resetTriggerPresetFlags(t)
					t.Setenv("SCION_CLI_MODE", "human")

					var putCount int
					withMockTriggerPresetHub(t, func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Content-Type", "application/json")
						switch {
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/trigger-presets":
							_ = json.NewEncoder(w).Encode(chatSchemas)
						case r.Method == http.MethodPost && r.URL.Path == "/api/v1/trigger-presets/compile":
							var req hubclient.CompileTriggerPresetRequest
							require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
							compiled, err := chat.CompilePreset(chat.CompilePresetRequest{
								Preset: req.Preset,
								Fields: req.Fields,
							})
							require.NoError(t, err)
							_ = json.NewEncoder(w).Encode(compiled)
						case r.Method == http.MethodPut && r.URL.Path == "/api/v1/projects/proj-1/trigger-sources/chat":
							putCount++
							w.WriteHeader(http.StatusOK)
						default:
							http.NotFound(w, r)
						}
					}, hubsync.CredentialKindOAuth)

					triggerPresetApplyName = "dry-run-" + tc.name
					triggerPresetApplyFields = []string{"instance=fast-s1", "conversation_kind=" + tc.convKind}
					triggerPresetApplyDryRun = true
					triggerPresetApplyEnableChatSource = enableFlag
					outputJSONFlag = jsonOut

					out := captureStdout(t, func() {
						require.NoError(t, runTriggerPresetApply(triggerPresetApplyCmd, []string{chat.PresetAutoReact}))
					})
					return out, putCount
				}

				withoutFlag, putWithout := runOnce(false, false)
				withFlag, putWith := runOnce(true, false)

				assert.Equal(t, 0, putWithout)
				assert.Equal(t, 0, putWith)
				assert.NotContains(t, withoutFlag, "not enabled")
				assert.NotContains(t, withoutFlag, "scion trigger chat enable")

				require.True(t, strings.HasPrefix(withFlag, withoutFlag), "dry-run with flag must only append the notice line")
				extra := strings.TrimPrefix(withFlag, withoutFlag)
				extraLines := strings.Split(strings.TrimSuffix(extra, "\n"), "\n")
				require.Len(t, extraLines, 1, "expected exactly one notice line, got: %q", extra)
				assert.Contains(t, extraLines[0], "not enabled")
				assert.Contains(t, extraLines[0], tc.manualCmd)

				jsonWithout, putJSONWithout := runOnce(false, true)
				jsonWith, putJSONWith := runOnce(true, true)
				assert.Equal(t, 0, putJSONWithout)
				assert.Equal(t, 0, putJSONWith)
				assert.Equal(t, jsonWithout, jsonWith, "--json dry-run output must be byte-identical with and without --enable-chat-source")
			})
		}
	})

	t.Run("proposal_submitted", func(t *testing.T) {
		for _, tc := range convCases {
			t.Run(tc.name, func(t *testing.T) {
				runOnce := func(enableFlag, jsonOut bool) (string, int) {
					resetTriggerPresetFlags(t)
					t.Setenv("SCION_CLI_MODE", "human")

					var putCount int
					withMockTriggerPresetHub(t, func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Content-Type", "application/json")
						switch {
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/trigger-presets":
							_ = json.NewEncoder(w).Encode(chatSchemas)
						case r.Method == http.MethodPost && r.URL.Path == "/api/v1/trigger-presets/compile":
							var req hubclient.CompileTriggerPresetRequest
							require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
							compiled, err := chat.CompilePreset(chat.CompilePresetRequest{
								Preset: req.Preset,
								Fields: req.Fields,
							})
							require.NoError(t, err)
							_ = json.NewEncoder(w).Encode(compiled)
						case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/triggers":
							w.WriteHeader(http.StatusAccepted)
							_ = json.NewEncoder(w).Encode(hubclient.RuleProposalSubmitResponse{
								Proposed: true,
								Proposal: hubclient.RuleProposalView{
									ID:     "prop-12456",
									Verb:   "trigger.create",
									Status: "pending",
								},
								DecisionRef: "dec-12456",
							})
						case r.Method == http.MethodPut && r.URL.Path == "/api/v1/projects/proj-1/trigger-sources/chat":
							putCount++
							w.WriteHeader(http.StatusOK)
						default:
							http.NotFound(w, r)
						}
					}, hubsync.CredentialKindOAuth)

					triggerPresetApplyName = "proposal-" + tc.name
					triggerPresetApplyFields = []string{"instance=fast-s1", "conversation_kind=" + tc.convKind}
					triggerPresetApplyEnableChatSource = enableFlag
					outputJSONFlag = jsonOut

					out := captureStdout(t, func() {
						require.NoError(t, runTriggerPresetApply(triggerPresetApplyCmd, []string{chat.PresetAutoReact}))
					})
					return out, putCount
				}

				withoutFlag, putWithout := runOnce(false, false)
				withFlag, putWith := runOnce(true, false)

				assert.Equal(t, 0, putWithout)
				assert.Equal(t, 0, putWith)
				assert.Contains(t, withoutFlag, "submitted for approval (proposal prop-12456, decision dec-12456)")
				assert.Contains(t, withoutFlag, "Check status: scion rule proposals show prop-12456")
				assert.NotContains(t, withoutFlag, "not enabled")
				assert.NotContains(t, withoutFlag, "scion trigger chat enable")

				require.True(t, strings.HasPrefix(withFlag, withoutFlag), "proposal path with flag must append the notice after existing submitted-for-approval output")
				extra := strings.TrimPrefix(withFlag, withoutFlag)
				extraLines := strings.Split(strings.TrimSuffix(extra, "\n"), "\n")
				require.Len(t, extraLines, 1, "expected exactly one notice line, got: %q", extra)
				assert.Contains(t, extraLines[0], "not enabled")
				assert.Contains(t, extraLines[0], tc.manualCmd)

				jsonWithout, putJSONWithout := runOnce(false, true)
				jsonWith, putJSONWith := runOnce(true, true)
				assert.Equal(t, 0, putJSONWithout)
				assert.Equal(t, 0, putJSONWith)
				assert.Equal(t, jsonWithout, jsonWith, "--json proposal output must be byte-identical with and without --enable-chat-source")
			})
		}
	})
}
