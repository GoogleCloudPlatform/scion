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

//go:build linux

package substrate

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestFindLiveUIDProcesses(t *testing.T) {
	procRoot := t.TempDir()
	writeProc := func(pid, status string) {
		t.Helper()
		dir := filepath.Join(procRoot, pid)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "status"), []byte(status), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// PID 1 (excluded), selfPID 42 (excluded), root process 10 (excluded),
	// zombie scion process 20 (excluded), live detached scion processes 100 and 200 (included).
	writeProc("1", "Name:\tsciontool\nState:\tS (sleeping)\nUid:\t1000\t1000\t1000\t1000\n")
	writeProc("42", "Name:\tself\nState:\tR (running)\nUid:\t1000\t1000\t1000\t1000\n")
	writeProc("10", "Name:\trootd\nState:\tS (sleeping)\nUid:\t0\t0\t0\t0\n")
	writeProc("20", "Name:\tdefunct\nState:\tZ (zombie)\nUid:\t1000\t1000\t1000\t1000\n")
	writeProc("100", "Name:\tnode\nState:\tS (sleeping)\nUid:\t1000\t1000\t1000\t1000\n")
	writeProc("200", "Name:\tdaemon\nState:\tR (running)\nUid:\t0\t1000\t1000\t1000\n")

	got, err := findLiveUIDProcesses(procRoot, 1000, 42)
	if err != nil {
		t.Fatalf("findLiveUIDProcesses: %v", err)
	}
	slices.Sort(got)
	want := []int{100, 200}
	if !slices.Equal(got, want) {
		t.Fatalf("pids = %v, want %v", got, want)
	}
}

func TestFindLiveUIDProcesses_FailsClosedOnUnreadableStatus(t *testing.T) {
	procRoot := t.TempDir()
	// Creating "status" as a directory guarantees reading it fails with EISDIR
	// regardless of whether the test runs as root or non-root.
	if err := os.MkdirAll(filepath.Join(procRoot, "300", "status"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := findLiveUIDProcesses(procRoot, 1000, 42); err == nil {
		t.Fatal("expected findLiveUIDProcesses to fail closed on unreadable /proc/<pid>/status")
	}
}
