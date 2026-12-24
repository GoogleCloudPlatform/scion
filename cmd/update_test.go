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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUpdateCommand_PlatformAndModeGates(t *testing.T) {
	assert.True(t, windowsAllowed["update"], "scion update must be allowed on Windows")
	assert.False(t, agentAllowed["update"], "scion update must be excluded from agentAllowed (human-mode only)")

	for _, name := range []string{
		"check", "dry-run", "source", "channel", "version",
		"allow-downgrade", "rollback", "yes", "force-replace",
	} {
		assert.NotNil(t, updateCmd.Flags().Lookup(name), "expected --%s flag on update command", name)
	}
}

func TestVersionCheck_SourceHubFailsClosedWithoutTouchingGitHub(t *testing.T) {
	setVersionTestState(t, "v1.0.0", "json")
	versionUpdateSource = "hub"
	http.DefaultClient = &http.Client{Transport: versionRoundTripper(func(*http.Request) (*http.Response, error) {
		t.Fatal("hub source must fail closed without calling GitHub")
		return nil, nil
	})}

	output := captureStdout(t, func() {
		require.NoError(t, runVersionCommand())
	})

	var result map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(output), &result))
	assert.Contains(t, result["updateError"], "hub")
	assert.Contains(t, result["updateError"], "no silent fallback")
}
