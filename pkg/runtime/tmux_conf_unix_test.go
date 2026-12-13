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

package runtime

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestTmuxConfRealExecution_FIFOFallsBackCleanly(t *testing.T) {
	realTmux, socketPath, binDir, argsLog := setupIsolatedTmux(t)

	homeDir := t.TempDir()
	confPath := filepath.Join(homeDir, ".tmux.conf")
	if err := syscall.Mkfifo(confPath, 0o644); err != nil {
		t.Fatalf("mkfifo .tmux.conf: %v", err)
	}

	// [ -f "$HOME/.tmux.conf" ] is false while [ -e "$HOME/.tmux.conf" ] is true
	// for a named pipe (FIFO), so the guard passes -f /dev/null and prevents
	// tmux's default lookup from blocking on the FIFO.
	_, stderr, err := runBuildTmuxStartCmdDetached(t, binDir, []string{"HOME=" + homeDir})
	if err != nil {
		t.Fatalf("start command with FIFO ~/.tmux.conf failed: %v (stderr: %s)", err, stderr)
	}
	if stderr != "" {
		t.Errorf("unexpected stderr with FIFO ~/.tmux.conf: %q", stderr)
	}
	windows := tmuxQuery(t, realTmux, socketPath, "list-windows", "-t", "scion", "-F", "#{window_name}")
	if windows != "agent\nshell" {
		t.Errorf("tmux windows = %q, want %q", windows, "agent\nshell")
	}
	loggedArgs, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("read args log: %v", err)
	}
	if !strings.Contains(string(loggedArgs), "-f /dev/null ") {
		t.Errorf("tmux should receive -f /dev/null for FIFO ~/.tmux.conf; got args: %q", string(loggedArgs))
	}
}
