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

package runtimebroker

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWorkspaceUpload_PutFileRefusesFIFOAndSymlink(t *testing.T) {
	ws := t.TempDir()
	regular := filepath.Join(ws, "regular.txt")
	require.NoError(t, os.WriteFile(regular, []byte("hello"), 0o644))
	require.NoError(t, os.Symlink(regular, filepath.Join(ws, "link.txt")))
	require.NoError(t, syscall.Mkfifo(filepath.Join(ws, "pipe.fifo"), 0o600))

	root, err := os.OpenRoot(ws)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()

	u := &signedUploader{
		st:   signedUploadSettings{sleep: noSleep}.resolved(),
		root: root,
	}

	for _, tc := range []struct {
		name string
		path string
		size int64
	}{
		{name: "symlink", path: "link.txt", size: 5},
		{name: "fifo", path: "pipe.fifo", size: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := u.putFile(
				context.Background(),
				1,
				0,
				transfer.FileInfo{Path: tc.path, Size: tc.size},
				api.WorkspaceUploadFile{Path: tc.path, URL: "https://example.invalid/" + tc.path},
			)
			assert.Equal(t, signedFileFailed, st)
			var ue *signedUploadError
			require.ErrorAs(t, err, &ue)
			assert.Equal(t, signedClassWrite, ue.Class)
		})
	}
}

func TestApplyFilePermissions_SkipsFIFOAndSymlink(t *testing.T) {
	ws := t.TempDir()
	regular := filepath.Join(ws, "regular.txt")
	require.NoError(t, os.WriteFile(regular, []byte("hello"), 0o600))
	require.NoError(t, os.Symlink(regular, filepath.Join(ws, "link.txt")))
	fifoPath := filepath.Join(ws, "pipe.fifo")
	require.NoError(t, syscall.Mkfifo(fifoPath, 0o600))

	srv := &Server{}
	err := srv.applyFilePermissions(ws, []transfer.FileInfo{
		{Path: "link.txt", Mode: "0755"},
		{Path: "pipe.fifo", Mode: "0755"},
	})
	assert.NoError(t, err)

	regInfo, err := os.Stat(regular)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), regInfo.Mode().Perm())

	fifoInfo, err := os.Lstat(fifoPath)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), fifoInfo.Mode().Perm())
}
