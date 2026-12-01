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

package maintenance

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// TestWriteUpdateState_ExplicitModeIgnoresUmask proves WriteUpdateState sets
// mode 0644 explicitly rather than relying on the process umask.
func TestWriteUpdateState_ExplicitModeIgnoresUmask(t *testing.T) {
	old := unix.Umask(0o077)
	t.Cleanup(func() { unix.Umask(old) })

	root := t.TempDir()
	st := UpdateState{
		Target:       "v0.3.0-preview.6",
		From:         "v0.3.0-preview.5",
		RunID:        "run-umask",
		Verified:     false,
		Migrated:     false,
		PreviousSafe: true,
	}
	if err := WriteUpdateState(root, st); err != nil {
		t.Fatalf("WriteUpdateState: %v", err)
	}
	fi, err := os.Stat(filepath.Join(root, UpdateStateFileName))
	if err != nil {
		t.Fatalf("stat update state: %v", err)
	}
	if got := fi.Mode().Perm(); got != 0o644 {
		t.Fatalf("mode = %#o, want 0644 under umask 0077", got)
	}
}
