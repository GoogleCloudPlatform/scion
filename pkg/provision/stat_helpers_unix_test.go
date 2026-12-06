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

package provision

import (
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fileCtime struct {
	sec  int64
	nsec int64
}

type fileStat struct {
	uid   uint32
	gid   uint32
	ctime fileCtime
}

func lstatDetails(t *testing.T, path string) fileStat {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("lstat %s: %v", path, err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("lstat %s: expected *syscall.Stat_t, got %T", path, info.Sys())
	}
	return fileStat{
		uid:   st.Uid,
		gid:   st.Gid,
		ctime: statCtime(st),
	}
}

func assertStateDirMode(t *testing.T, path string) {
	t.Helper()
	var st syscall.Stat_t
	require.NoError(t, syscall.Stat(path, &st))
	// Stat_t.Mode is uint32 on linux and uint16 on darwin.
	assert.Equal(t, uint32(stateDirMode), uint32(st.Mode)&0o7777)
}

func fileInfoNlink(t *testing.T, fi os.FileInfo) uint64 {
	t.Helper()
	st, ok := fi.Sys().(*syscall.Stat_t)
	require.True(t, ok, "expected *syscall.Stat_t, got %T", fi.Sys())
	return uint64(st.Nlink)
}

func createTestFIFO(t *testing.T, path string, mode uint32) {
	t.Helper()
	require.NoError(t, syscall.Mkfifo(path, mode))
}
