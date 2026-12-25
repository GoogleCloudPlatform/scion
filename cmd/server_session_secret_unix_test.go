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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnsureWorkstationSessionSecret_UnixPermissionsAndSymlink(t *testing.T) {
	syntheticSecret := strings.Repeat("a1", workstationSessionSecretBytes) + "\n"

	t.Run("created with 0600 mode", func(t *testing.T) {
		dir := t.TempDir()
		_, err := ensureWorkstationSessionSecret(dir)
		require.NoError(t, err)

		fi, err := os.Stat(filepath.Join(dir, workstationSessionSecretFileName))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
	})

	t.Run("refuses group/world-readable file without overwriting", func(t *testing.T) {
		dir := t.TempDir()
		p := filepath.Join(dir, workstationSessionSecretFileName)
		require.NoError(t, os.WriteFile(p, []byte(syntheticSecret), 0o600))
		require.NoError(t, os.Chmod(p, 0o644))

		got, err := ensureWorkstationSessionSecret(dir)
		require.Error(t, err)
		assert.Empty(t, got)
		assert.NotContains(t, err.Error(), strings.TrimSpace(syntheticSecret))

		raw, readErr := os.ReadFile(p)
		require.NoError(t, readErr)
		assert.Equal(t, syntheticSecret, string(raw), "too-open file must not be overwritten")
	})

	t.Run("refuses unreadable file without overwriting", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses 0000 read permissions")
		}
		dir := t.TempDir()
		p := filepath.Join(dir, workstationSessionSecretFileName)
		require.NoError(t, os.WriteFile(p, []byte(syntheticSecret), 0o600))
		require.NoError(t, os.Chmod(p, 0o000))
		t.Cleanup(func() { _ = os.Chmod(p, 0o600) })

		got, err := ensureWorkstationSessionSecret(dir)
		require.Error(t, err)
		assert.Empty(t, got)

		require.NoError(t, os.Chmod(p, 0o600))
		raw, readErr := os.ReadFile(p)
		require.NoError(t, readErr)
		assert.Equal(t, syntheticSecret, string(raw), "unreadable file must not be overwritten")
	})

	t.Run("refuses symlink without overwriting target", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(t.TempDir(), "elsewhere")
		require.NoError(t, os.WriteFile(target, []byte(syntheticSecret), 0o600))
		require.NoError(t, os.Symlink(target, filepath.Join(dir, workstationSessionSecretFileName)))

		got, err := ensureWorkstationSessionSecret(dir)
		require.Error(t, err)
		assert.Empty(t, got)

		raw, readErr := os.ReadFile(target)
		require.NoError(t, readErr)
		assert.Equal(t, syntheticSecret, string(raw), "symlink target must not be modified")
	})
}
