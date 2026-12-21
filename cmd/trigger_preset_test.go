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
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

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
