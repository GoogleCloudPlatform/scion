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

package hubsync

import (
	"path/filepath"
	"syscall"
	"testing"
)

func TestReadAgentTokenFile_RefusesFIFO(t *testing.T) {
	home := agentHome(t)
	if err := syscall.Mkfifo(filepath.Join(home, ".scion", "scion-token"), 0o600); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}
	got, warn := readAgentTokenFileBounded(t)
	if got != "" {
		t.Errorf("got %q from a FIFO, want empty", got)
	}
	if warn == "" {
		t.Error("expected a warning for a refused token file")
	}
}
