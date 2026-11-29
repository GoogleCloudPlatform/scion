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
