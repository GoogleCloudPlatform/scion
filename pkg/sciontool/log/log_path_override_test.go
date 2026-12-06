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

package log

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLogPath_OverrideHonoured(t *testing.T) {
	dir := t.TempDir()
	wantPath := filepath.Join(dir, "sandbox-agent.log")
	t.Setenv(EnvLogPath, wantPath)

	SetLogPath("")
	t.Cleanup(func() { SetLogPath(filepath.Join(t.TempDir(), "cleanup.log")) })

	Init()

	mu.Lock()
	gotPath := logPath
	mu.Unlock()
	if gotPath != wantPath {
		t.Fatalf("logPath = %q, want %q", gotPath, wantPath)
	}

	Info("sandboxed log entry")

	data, err := os.ReadFile(wantPath)
	if err != nil {
		t.Fatalf("read %s: %v", wantPath, err)
	}
	if !strings.Contains(string(data), "sandboxed log entry") {
		t.Fatalf("expected sandboxed log entry in %s, got %q", wantPath, string(data))
	}
}

func TestLogPath_UnsetFallsBackToDefault(t *testing.T) {
	for _, val := range []string{"", "   "} {
		t.Run("env="+val, func(t *testing.T) {
			t.Setenv(EnvLogPath, val)
			got := resolveDefaultLogPath()
			if _, err := os.Stat("/home/scion"); err == nil {
				if got != "/home/scion/agent.log" {
					t.Fatalf("resolveDefaultLogPath() = %q, want /home/scion/agent.log", got)
				}
			} else {
				wantHome := os.Getenv("HOME")
				if wantHome == "" {
					wantHome = "/home/scion"
				}
				want := filepath.Join(wantHome, "agent.log")
				if got != want {
					t.Fatalf("resolveDefaultLogPath() = %q, want %q", got, want)
				}
			}
		})
	}
}

func TestLogPath_SetLogPathTakesPrecedenceOverEnv(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, "env.log")
	explicitPath := filepath.Join(dir, "explicit.log")
	t.Setenv(EnvLogPath, envPath)

	SetLogPath(explicitPath)
	t.Cleanup(func() { SetLogPath(filepath.Join(t.TempDir(), "cleanup.log")) })

	Init()
	Info("explicit path wins")

	data, err := os.ReadFile(explicitPath)
	if err != nil {
		t.Fatalf("read %s: %v", explicitPath, err)
	}
	if !strings.Contains(string(data), "explicit path wins") {
		t.Fatalf("expected log line in %s, got %q", explicitPath, string(data))
	}
	if _, err := os.Stat(envPath); !os.IsNotExist(err) {
		t.Fatalf("expected env path %s not to exist, stat err = %v", envPath, err)
	}
}
