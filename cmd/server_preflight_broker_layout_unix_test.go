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

//go:build unix

package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/preflight"
)

func TestServerPreflight_BrokerLayoutExitCodesAndReadOnly(t *testing.T) {
	oldOverlay := config.GetGlobalSettingsOverlay()
	t.Cleanup(func() { config.SetGlobalSettingsOverlay(oldOverlay) })
	config.SetGlobalSettingsOverlay(nil)
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "SCION_SERVER_") || strings.HasPrefix(k, "SCION_HUB_") || k == preflightDBEnv {
			t.Setenv(k, v)
			require.NoError(t, os.Unsetenv(k))
		}
	}

	oldMask := syscall.Umask(0o002)
	defer syscall.Umask(oldMask)

	const projID = "12345678-1234-1234-1234-1234567890ab"

	t.Run("exits 3 on unrepairable findings with zero filesystem writes", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		globalDir := filepath.Join(home, ".scion")
		wwDir := filepath.Join(globalDir, "launch-markers")
		projDir := filepath.Join(globalDir, "projects", "broken-proj")
		for _, d := range []string{globalDir, filepath.Join(globalDir, "projects"), projDir} {
			require.NoError(t, os.MkdirAll(d, 0o755))
			require.NoError(t, os.Chmod(d, 0o755))
		}
		require.NoError(t, os.MkdirAll(wwDir, 0o777))
		require.NoError(t, os.Chmod(wwDir, 0o777))
		require.NoError(t, os.Symlink("/etc/hosts", filepath.Join(projDir, ".scion")))
		require.NoError(t, os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte("schema_version: \"1\"\n"), 0o600))

		before := snapshotDoctorTree(t, globalDir)
		stdout, _, err := runPreflightForTest(t, preflightOptions{
			settingsOnly: true,
			configPath:   globalDir,
			format:       "json",
		})
		after := snapshotDoctorTree(t, globalDir)
		assert.Equal(t, before, after, "preflight must perform zero filesystem writes")

		require.Error(t, err)
		assert.Equal(t, 3, exitCodeFor(err))

		var rep preflight.Report
		require.NoError(t, json.Unmarshal([]byte(stdout), &rep), "stdout: %s", stdout)
		assert.Equal(t, 2, rep.Blocking)
		codes := make([]string, 0, len(rep.Findings))
		for _, f := range rep.Findings {
			codes = append(codes, f.Code)
		}
		assert.Contains(t, codes, preflight.BrokerPrivateStatePermissionsCheckName+".unrepairable")
		assert.Contains(t, codes, preflight.BrokerRetiredMarkersCheckName+".unrepairable")
	})

	t.Run("exits 0 on repairable-only and advisory findings with zero filesystem writes", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		globalDir := filepath.Join(home, ".scion")
		slug := "migratable-proj"
		projDir := filepath.Join(globalDir, "projects", slug)
		debrisDir := filepath.Join(projDir, "agents", "leftover-agent")
		cfgDir := filepath.Join(globalDir, "project-configs", slug+"__12345678", ".scion")
		for _, d := range []string{globalDir, filepath.Join(globalDir, "projects"), projDir, filepath.Join(projDir, "agents"), debrisDir, filepath.Join(globalDir, "project-configs"), filepath.Join(globalDir, "project-configs", slug+"__12345678"), cfgDir} {
			require.NoError(t, os.MkdirAll(d, 0o755))
			require.NoError(t, os.Chmod(d, 0o755))
		}
		markerBody := fmt.Sprintf("project-id: %s\nproject-slug: %s\nproject-name: Migratable\n", projID, slug)
		require.NoError(t, os.WriteFile(filepath.Join(projDir, ".scion"), []byte(markerBody), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte("schema_version: \"1\"\n"), 0o600))

		before := snapshotDoctorTree(t, globalDir)
		stdout, stderr, err := runPreflightForTest(t, preflightOptions{
			settingsOnly: true,
			configPath:   globalDir,
			format:       "json",
		})
		after := snapshotDoctorTree(t, globalDir)
		assert.Equal(t, before, after, "preflight must perform zero filesystem writes")
		require.NoError(t, err, "stderr: %s", stderr)

		var rep preflight.Report
		require.NoError(t, json.Unmarshal([]byte(stdout), &rep), "stdout: %s", stdout)
		assert.Equal(t, 0, rep.Blocking)
		assert.Equal(t, 1, rep.Warnings)
		codes := make([]string, 0, len(rep.Findings))
		for _, f := range rep.Findings {
			codes = append(codes, f.Code)
		}
		assert.Contains(t, codes, preflight.BrokerRetiredMarkersCheckName+".migratable")
		assert.Contains(t, codes, preflight.BrokerRetiredMarkersCheckName+".bare_root_debris")
	})
}
