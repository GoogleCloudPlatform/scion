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

package hub

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// TestWriteRootFile_ExplicitModeIgnoresUmask proves writeRootFile applies mode
// 0644 explicitly on both create and atomic replace, independent of the
// process umask.
func TestWriteRootFile_ExplicitModeIgnoresUmask(t *testing.T) {
	old := unix.Umask(0o077)
	t.Cleanup(func() { unix.Umask(old) })

	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()

	require.NoError(t, writeRootFile(root, "project-id", "proj-1\n"))
	fi, err := os.Lstat(filepath.Join(dir, "project-id"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o644), fi.Mode().Perm(), "initial create mode under umask 0077")

	require.NoError(t, writeRootFile(root, "project-id", "proj-2\n"))
	fi, err = os.Lstat(filepath.Join(dir, "project-id"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o644), fi.Mode().Perm(), "atomic replace mode under umask 0077")
}

// TestWelcomeWriteFile_ExplicitModeIgnoresUmask proves welcomeWriteFile
// applies the caller's explicit file mode regardless of the process umask.
func TestWelcomeWriteFile_ExplicitModeIgnoresUmask(t *testing.T) {
	old := unix.Umask(0o077)
	t.Cleanup(func() { unix.Umask(old) })

	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()

	require.NoError(t, welcomeWriteFile(root, "tpl/config.yaml", []byte("ok: true\n"), 0o644))
	fi, err := os.Lstat(filepath.Join(dir, "tpl", "config.yaml"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o644), fi.Mode().Perm(), "welcomeWriteFile mode under umask 0077")
}
