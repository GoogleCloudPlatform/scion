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
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBuildTriggerCreateRequestFromPreset_CommandReviewGolden verifies that the
// checked-in CLI create-request goldens under pkg/hub/trigger/github/testdata/presets/
// stay byte-identical to what `scion trigger preset apply github.command --field command=review`
// builds via buildTriggerCreateRequestFromPreset. Web Vitest parity tests read
// these same goldens so any CLI request-shape drift breaks CI.
func TestBuildTriggerCreateRequestFromPreset_CommandReviewGolden(t *testing.T) {
	presetsDir := filepath.Join("..", "pkg", "hub", "trigger", "github", "testdata", "presets")
	compiledBytes, err := os.ReadFile(filepath.Join(presetsDir, "command__default.golden.json"))
	require.NoError(t, err)

	var compiled hubclient.CompiledTriggerPreset
	require.NoError(t, json.Unmarshal(compiledBytes, &compiled))

	cases := []struct {
		name       string
		goldenFile string
		setupFlags func()
	}{
		{
			name:       "dispatch_agent",
			goldenFile: "cli_create_request__command_review_dispatch.golden.json",
			setupFlags: func() {
				triggerPresetApplyName = "github-review"
				triggerPresetApplyAction = "dispatch-agent"
				triggerPresetApplyDispatchFlags.template = "code-reviewer"
				triggerPresetApplyDispatchFlags.task = "Review this PR"
			},
		},
		{
			name:       "message",
			goldenFile: "cli_create_request__command_review_message.golden.json",
			setupFlags: func() {
				triggerPresetApplyName = "github-review"
				triggerPresetApplyAction = "message"
				triggerPresetApplyAgent = "lead"
				triggerPresetApplyMessage = "Handle /review"
				triggerPresetApplyWake = true
			},
		},
	}

	update := os.Getenv("UPDATE_CLI_PRESET_GOLDENS") == "1"

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetTriggerPresetFlags(t)
			tc.setupFlags()

			action, _, err := validateTriggerPresetApplyAction(nil, false)
			require.NoError(t, err)

			req, err := buildTriggerCreateRequestFromPreset(
				triggerPresetApplyName,
				triggerPresetApplyDescription,
				"github",
				&compiled,
				action,
			)
			require.NoError(t, err)

			got, err := json.MarshalIndent(req, "", "  ")
			require.NoError(t, err)
			got = append(got, '\n')

			goldenPath := filepath.Join(presetsDir, tc.goldenFile)
			if update {
				require.NoError(t, os.WriteFile(goldenPath, got, 0o644))
				return
			}

			want, err := os.ReadFile(goldenPath)
			require.NoError(t, err, "missing golden %s; run with UPDATE_CLI_PRESET_GOLDENS=1 to generate", goldenPath)
			assert.Equal(t, string(want), string(got))
		})
	}
}

// TestBuildTriggerCreateRequestFromPreset_EventAutomationsGolden verifies that
// the checked-in CLI create-request goldens for event automation presets
// (pr_opened, pr_updated, issue_opened, label_added, review_submitted) stay
// byte-identical to `scion trigger preset apply <preset>`. Web Vitest parity
// tests read these goldens to verify web-created event automation triggers
// match the CLI after hub normalization (M5.3a).
func TestBuildTriggerCreateRequestFromPreset_EventAutomationsGolden(t *testing.T) {
	presetsDir := filepath.Join("..", "pkg", "hub", "trigger", "github", "testdata", "presets")
	update := os.Getenv("UPDATE_CLI_PRESET_GOLDENS") == "1"

	cases := []struct {
		name           string
		compiledGolden string
		goldenFile     string
		setupFlags     func()
	}{
		{
			name:           "pr_opened_dispatch_ack",
			compiledGolden: "pr_opened__default.golden.json",
			goldenFile:     "cli_create_request__pr_opened_dispatch_ack.golden.json",
			setupFlags: func() {
				triggerPresetApplyName = "github-pr-opened"
				triggerPresetApplyAction = "dispatch-agent"
				triggerPresetApplyDispatchFlags.template = "code-reviewer"
				triggerPresetApplyDispatchFlags.task = "Review opened PR"
				triggerPresetApplyDispatchFlags.githubToken = "installation"
				triggerPresetApplyDispatchFlags.ackComment = "Started **${result.agent_name}**."
			},
		},
		{
			name:           "pr_updated_message",
			compiledGolden: "pr_updated__default.golden.json",
			goldenFile:     "cli_create_request__pr_updated_message.golden.json",
			setupFlags: func() {
				triggerPresetApplyName = "github-pr-updated"
				triggerPresetApplyAction = "message"
				triggerPresetApplyAgent = "reviewer"
				triggerPresetApplyMessage = "New commits pushed"
				triggerPresetApplyWake = true
			},
		},
		{
			name:           "issue_opened_comment",
			compiledGolden: "issue_opened__default.golden.json",
			goldenFile:     "cli_create_request__issue_opened_comment.golden.json",
			setupFlags: func() {
				triggerPresetApplyName = "github-issue-opened"
				triggerPresetApplyComment = "Thanks for opening this issue!"
			},
		},
		{
			name:           "label_added_dispatch_user_token",
			compiledGolden: "label_added__default.golden.json",
			goldenFile:     "cli_create_request__label_added_dispatch_user_token.golden.json",
			setupFlags: func() {
				triggerPresetApplyName = "github-label-agent-review"
				triggerPresetApplyAction = "dispatch-agent"
				triggerPresetApplyDispatchFlags.template = "reviewer"
				triggerPresetApplyDispatchFlags.task = "Handle labeled item"
				triggerPresetApplyDispatchFlags.githubToken = "user_preferred"
			},
		},
		{
			name:           "review_submitted_dispatch",
			compiledGolden: "review_submitted__default.golden.json",
			goldenFile:     "cli_create_request__review_submitted_dispatch.golden.json",
			setupFlags: func() {
				triggerPresetApplyName = "github-review-submitted"
				triggerPresetApplyAction = "dispatch-agent"
				triggerPresetApplyDispatchFlags.template = "responder"
				triggerPresetApplyDispatchFlags.task = "Address review feedback"
				triggerPresetApplyDispatchFlags.githubToken = "installation"
			},
		},
		{
			name:           "ci_completed_message_self",
			compiledGolden: "ci_completed__default.golden.json",
			goldenFile:     "cli_create_request__ci_completed_message_self.golden.json",
			setupFlags: func() {
				t.Setenv("SCION_AGENT_ID", "00000000-0000-4000-8000-000000000042")
				triggerPresetApplyPR = "octo-org/octo-repo#42"
				triggerPresetApplyMessageSelf = true
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			compiledBytes, err := os.ReadFile(filepath.Join(presetsDir, tc.compiledGolden))
			require.NoError(t, err)

			var compiled hubclient.CompiledTriggerPreset
			require.NoError(t, json.Unmarshal(compiledBytes, &compiled))

			resetTriggerPresetFlags(t)
			tc.setupFlags()

			action, _, err := validateTriggerPresetApplyAction(nil, false)
			require.NoError(t, err)

			_, prRef, err := effectiveTriggerPresetFields()
			require.NoError(t, err)

			req, err := buildTriggerCreateRequestFromPreset(
				resolveTriggerPresetApplyName(prRef),
				triggerPresetApplyDescription,
				"github",
				&compiled,
				action,
			)
			require.NoError(t, err)

			got, err := json.MarshalIndent(req, "", "  ")
			require.NoError(t, err)
			got = append(got, '\n')

			goldenPath := filepath.Join(presetsDir, tc.goldenFile)
			if update {
				require.NoError(t, os.WriteFile(goldenPath, got, 0o644))
				return
			}

			want, err := os.ReadFile(goldenPath)
			require.NoError(t, err, "missing golden %s; run with UPDATE_CLI_PRESET_GOLDENS=1 to generate", goldenPath)
			assert.Equal(t, string(want), string(got))
		})
	}
}
