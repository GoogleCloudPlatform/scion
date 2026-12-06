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

//go:build !unix

package provision

import (
	"os"
	"testing"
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

func lstatDetails(t *testing.T, _ string) fileStat {
	t.Helper()
	t.Skip("ctime/uid check requires Unix syscall.Stat_t")
	return fileStat{}
}

func assertStateDirMode(t *testing.T, _ string) {
	t.Helper()
	t.Skip("POSIX mode-bit check requires Unix syscall.Stat_t")
}

func fileInfoNlink(t *testing.T, _ os.FileInfo) uint64 {
	t.Helper()
	t.Skip("link count check requires Unix syscall.Stat_t")
	return 0
}

func createTestFIFO(t *testing.T, _ string, _ uint32) {
	t.Helper()
	t.Skip("FIFO check requires Unix syscall.Mkfifo")
}
