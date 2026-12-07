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
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	scionruntime "github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

func snapshotDoctorTree(t *testing.T, root string) map[string]string {
	t.Helper()
	snap := make(map[string]string)
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		snap[rel] = fmt.Sprintf("%o|%d|%d", info.Mode(), info.Size(), info.ModTime().UnixNano())
		return nil
	})
	require.NoError(t, err)
	return snap
}

func runDoctorRuntimeJSON(t *testing.T, home string) doctorJSON {
	t.Helper()
	t.Setenv("HOME", home)
	var out bytes.Buffer
	r := &doctorReport{stdout: &out, json: true}
	deps := defaultDoctorDeps()
	require.NoError(t, r.execute(doctorSectionSet{runtime: true}, deps))

	var doc doctorJSON
	require.NoError(t, json.Unmarshal(out.Bytes(), &doc), "stdout: %s", out.String())
	return doc
}

func findDoctorCheck(t *testing.T, checks []scionruntime.CheckResult, name string) scionruntime.CheckResult {
	t.Helper()
	for _, c := range checks {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("missing doctor check %q in %+v", name, checks)
	return scionruntime.CheckResult{}
}

func TestDoctorJSON_BrokerLayoutChecksAndReadOnly(t *testing.T) {
	oldMask := syscall.Umask(0o002)
	defer syscall.Umask(oldMask)

	// Run from a temp cwd with no .scion so resolveActiveProjectPath does not
	// pick up the repo's workspace.
	cwd := t.TempDir()
	t.Chdir(cwd)

	const projID = "12345678-1234-1234-1234-1234567890ab"

	t.Run("clean global dir reports pass for both checks", func(t *testing.T) {
		home := t.TempDir()
		globalDir := filepath.Join(home, ".scion")
		require.NoError(t, os.MkdirAll(globalDir, 0o755))
		require.NoError(t, os.Chmod(globalDir, 0o755))

		before := snapshotDoctorTree(t, globalDir)
		doc := runDoctorRuntimeJSON(t, home)
		after := snapshotDoctorTree(t, globalDir)
		assert.Equal(t, before, after, "doctor must perform zero filesystem writes")

		ps := findDoctorCheck(t, doc.Runtime.Checks, doctorBrokerPrivateStateCheckName)
		rm := findDoctorCheck(t, doc.Runtime.Checks, doctorBrokerRetiredMarkersCheckName)
		assert.Equal(t, "pass", ps.Status)
		assert.Equal(t, "pass", rm.Status)
	})

	t.Run("migratable marker and bare-root debris report warn with zero writes", func(t *testing.T) {
		home := t.TempDir()
		globalDir := filepath.Join(home, ".scion")
		slug := "proj-warn"
		projDir := filepath.Join(globalDir, "projects", slug)
		debrisDir := filepath.Join(projDir, "agents", "agent-a")
		cfgDir := filepath.Join(globalDir, "project-configs", slug+"__12345678", ".scion")
		for _, d := range []string{globalDir, filepath.Join(globalDir, "projects"), projDir, filepath.Join(projDir, "agents"), debrisDir, filepath.Join(globalDir, "project-configs"), filepath.Join(globalDir, "project-configs", slug+"__12345678"), cfgDir} {
			require.NoError(t, os.MkdirAll(d, 0o755))
			require.NoError(t, os.Chmod(d, 0o755))
		}
		markerBody := fmt.Sprintf("project-id: %s\nproject-slug: %s\nproject-name: Proj Warn\n", projID, slug)
		require.NoError(t, os.WriteFile(filepath.Join(projDir, ".scion"), []byte(markerBody), 0o644))

		before := snapshotDoctorTree(t, globalDir)
		doc := runDoctorRuntimeJSON(t, home)
		after := snapshotDoctorTree(t, globalDir)
		assert.Equal(t, before, after, "doctor must perform zero filesystem writes")

		ps := findDoctorCheck(t, doc.Runtime.Checks, doctorBrokerPrivateStateCheckName)
		rm := findDoctorCheck(t, doc.Runtime.Checks, doctorBrokerRetiredMarkersCheckName)
		assert.Equal(t, "pass", ps.Status)
		assert.Equal(t, "warn", rm.Status)
		assert.Contains(t, rm.Remediation, "rm -rf")
		assert.Contains(t, rm.Remediation, "broker.layout_repair")
	})

	t.Run("unrepairable permission and marker report fail with zero writes", func(t *testing.T) {
		home := t.TempDir()
		globalDir := filepath.Join(home, ".scion")
		wwDir := filepath.Join(globalDir, "launch-markers")
		projDir := filepath.Join(globalDir, "projects", "proj-bad")
		for _, d := range []string{globalDir, filepath.Join(globalDir, "projects"), projDir} {
			require.NoError(t, os.MkdirAll(d, 0o755))
			require.NoError(t, os.Chmod(d, 0o755))
		}
		require.NoError(t, os.MkdirAll(wwDir, 0o777))
		require.NoError(t, os.Chmod(wwDir, 0o777))
		require.NoError(t, os.Symlink("/etc/hosts", filepath.Join(projDir, ".scion")))

		before := snapshotDoctorTree(t, globalDir)
		doc := runDoctorRuntimeJSON(t, home)
		after := snapshotDoctorTree(t, globalDir)
		assert.Equal(t, before, after, "doctor must perform zero filesystem writes")

		ps := findDoctorCheck(t, doc.Runtime.Checks, doctorBrokerPrivateStateCheckName)
		rm := findDoctorCheck(t, doc.Runtime.Checks, doctorBrokerRetiredMarkersCheckName)
		assert.Equal(t, "fail", ps.Status)
		assert.Contains(t, ps.Remediation, "chmod o-w")
		assert.Equal(t, "fail", rm.Status)
		assert.NotEmpty(t, rm.Remediation)
		assert.Equal(t, "fail", doc.Status)
	})
}

func TestDoctorLongHelp_DocumentsManualDowngradeReversal(t *testing.T) {
	assert.Contains(t, doctorCmd.Long, "retired-workspace-marker")
	assert.Contains(t, doctorCmd.Long, "broker-private-state")
	assert.Contains(t, doctorCmd.Long, "broker-retired-markers")
}
