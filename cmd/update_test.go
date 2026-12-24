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
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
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

func resetUpdateFlags(t *testing.T) {
	t.Helper()
	origCheck := updateCheck
	origDryRun := updateDryRun
	origSource := updateSource
	origChannel := updateChannel
	origVersion := updateVersion
	origAllowDowngrade := updateAllowDowngrade
	origRollback := updateRollback
	origYes := updateYes
	origForceReplace := updateForceReplace
	t.Cleanup(func() {
		updateCheck = origCheck
		updateDryRun = origDryRun
		updateSource = origSource
		updateChannel = origChannel
		updateVersion = origVersion
		updateAllowDowngrade = origAllowDowngrade
		updateRollback = origRollback
		updateYes = origYes
		updateForceReplace = origForceReplace
	})
	updateCheck = false
	updateDryRun = false
	updateSource = ""
	updateChannel = ""
	updateVersion = ""
	updateAllowDowngrade = false
	updateRollback = false
	updateYes = false
	updateForceReplace = false
}

func TestUpdateCommand_RollbackMutuallyExclusiveFlags(t *testing.T) {
	cases := []struct {
		name  string
		setup func()
		want  string
	}{
		{name: "rollback with dry-run", setup: func() { updateRollback = true; updateDryRun = true }, want: "--dry-run"},
		{name: "rollback with check", setup: func() { updateRollback = true; updateCheck = true }, want: "--check"},
		{name: "rollback with source", setup: func() { updateRollback = true; updateSource = "github" }, want: "--source"},
		{name: "rollback with channel", setup: func() { updateRollback = true; updateChannel = "stable" }, want: "--channel"},
		{name: "rollback with version", setup: func() { updateRollback = true; updateVersion = "v1.0.0" }, want: "--version"},
		{name: "rollback with allow-downgrade", setup: func() { updateRollback = true; updateAllowDowngrade = true }, want: "--allow-downgrade"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetUpdateFlags(t)
			home := t.TempDir()
			t.Setenv("HOME", home)

			// Seed a fake target binary and backup state so any accidental rollback would touch it.
			targetPath := filepath.Join(t.TempDir(), "scion")
			origBytes := []byte("untouched-binary-bytes")
			require.NoError(t, os.WriteFile(targetPath, origBytes, 0o755))

			tc.setup()
			c := &cobra.Command{}
			c.SetContext(context.Background())
			err := runUpdate(c, nil)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "--rollback")
			assert.Contains(t, err.Error(), tc.want)

			got, rerr := os.ReadFile(targetPath)
			require.NoError(t, rerr)
			assert.Equal(t, origBytes, got, "target binary must remain untouched")
		})
	}
}
