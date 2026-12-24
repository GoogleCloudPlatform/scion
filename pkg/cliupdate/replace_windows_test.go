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

//go:build windows

package cliupdate

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/internal/testutil/wintest"
	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWindowsStaleOldBinaryGuard_RefusesJunctionAndRemovesRegular(t *testing.T) {
	dir := t.TempDir()
	oldFile := filepath.Join(dir, "scion.exe.old")

	// Regular .old file is removed cleanly.
	require.NoError(t, os.WriteFile(oldFile, []byte("stale"), 0o600))
	require.NoError(t, CheckStaleOldBinaryGuard(oldFile))
	_, err := os.Stat(oldFile)
	assert.True(t, os.IsNotExist(err))

	// Junction at .old is refused and its target is untouched.
	victimDir := t.TempDir()
	victimFile := filepath.Join(victimDir, "keep.txt")
	require.NoError(t, os.WriteFile(victimFile, []byte("keep"), 0o600))
	wintest.MustJunction(t, victimDir, oldFile)

	err = CheckStaleOldBinaryGuard(oldFile)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reparse")
	data, rerr := os.ReadFile(victimFile)
	require.NoError(t, rerr)
	assert.Equal(t, "keep", string(data))
}

func TestWindowsRemoveDirSafe_RefusesJunction(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "run-1")
	require.NoError(t, os.MkdirAll(sub, 0o700))

	victimDir := t.TempDir()
	victimFile := filepath.Join(victimDir, "keep.txt")
	require.NoError(t, os.WriteFile(victimFile, []byte("keep"), 0o600))
	wintest.MustJunction(t, victimDir, filepath.Join(sub, "link"))

	err := RemoveDirSafe(root, sub)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reparse")
	data, rerr := os.ReadFile(victimFile)
	require.NoError(t, rerr)
	assert.Equal(t, "keep", string(data))
}

func TestWindowsAtomicReplace_SwapsAndRollsBackOnSelfCheckFailure(t *testing.T) {
	binDir := t.TempDir()
	targetPath := filepath.Join(binDir, "scion.exe")
	require.NoError(t, os.WriteFile(targetPath, []byte("v1.0.0-binary"), 0o600))

	stagedPath := filepath.Join(t.TempDir(), "scion.exe")
	require.NoError(t, os.WriteFile(stagedPath, []byte("v1.1.0-binary"), 0o600))

	updateTree, err := privatefs.OpenTree(filepath.Join(t.TempDir(), "update"), privatefs.TreeOptions{CreateAnchor: true})
	require.NoError(t, err)
	defer func() { _ = updateTree.Close() }()

	// Successful swap.
	backupName, backupSHA, err := atomicReplace(
		context.Background(),
		targetPath,
		stagedPath,
		updateTree,
		"v1.0.0",
		"v1.1.0",
		func(ctx context.Context, binaryPath, expectedTag string) error {
			b, err := os.ReadFile(binaryPath)
			require.NoError(t, err)
			assert.Equal(t, "v1.1.0-binary", string(b))
			return nil
		},
	)
	require.NoError(t, err)
	assert.Equal(t, "scion-v1.0.0.exe", backupName)
	assert.NotEmpty(t, backupSHA)

	got, err := os.ReadFile(targetPath)
	require.NoError(t, err)
	assert.Equal(t, "v1.1.0-binary", string(got))

	// Failed post-swap self-check restores previous binary.
	badStaged := filepath.Join(t.TempDir(), "bad.exe")
	require.NoError(t, os.WriteFile(badStaged, []byte("bad-binary"), 0o600))
	_, _, err = atomicReplace(
		context.Background(),
		targetPath,
		badStaged,
		updateTree,
		"v1.1.0",
		"v1.2.0",
		func(ctx context.Context, binaryPath, expectedTag string) error {
			return ErrSelfCheckFailed
		},
	)
	require.Error(t, err)
	got, err = os.ReadFile(targetPath)
	require.NoError(t, err)
	assert.Equal(t, "v1.1.0-binary", string(got))
}
