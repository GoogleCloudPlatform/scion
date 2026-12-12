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

package runtime

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
)

func TestBuildTmuxStartCmd_LoadsUserTmuxConf(t *testing.T) {
	agentWindow := tmuxAgentWindowCmd("sh", "'claude'")

	for _, tc := range []struct {
		name      string
		end       tmuxSessionEnd
		wantTrail string
	}{
		{
			name:      "attach",
			end:       tmuxAttachSession,
			wantTrail: `\; attach-session -t scion`,
		},
		{
			name:      "poll",
			end:       tmuxPollSession,
			wantTrail: "; while tmux has-session -t scion 2>/dev/null; do sleep 2; done",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := buildTmuxStartCmd(agentWindow, tc.end)
			if !strings.Contains(cmd, `-f "$HOME/.tmux.conf"`) {
				t.Errorf("buildTmuxStartCmd() missing guarded -f \"$HOME/.tmux.conf\": %s", cmd)
			}
			if !strings.Contains(cmd, `tmux "$@" new-session -d -s scion -n agent`) {
				t.Errorf("buildTmuxStartCmd() missing tmux \"$@\" new-session invocation: %s", cmd)
			}
			if !strings.HasSuffix(cmd, tc.wantTrail) {
				t.Errorf("buildTmuxStartCmd() suffix mismatch\ngot:  %s\nwant suffix: %s", cmd, tc.wantTrail)
			}
			if count := strings.Count(cmd, agentWindow); count != 1 {
				t.Errorf("agentWindowCmd appears %d times in buildTmuxStartCmd(), want exactly 1 (must not duplicate task payload)", count)
			}
		})
	}
}

func TestTmuxConfLoading_AllRuntimeStartBuilders(t *testing.T) {
	cfg := RunConfig{
		Name:         "tmux-conf-agent",
		Image:        "scion-agent:latest",
		UnixUsername: "scion",
		Harness:      &harness.Generic{},
		Task:         "hello",
	}

	t.Run("docker/podman/apple buildCommonRunArgs", func(t *testing.T) {
		args, err := buildCommonRunArgs(cfg)
		if err != nil {
			t.Fatalf("buildCommonRunArgs: %v", err)
		}
		joined := strings.Join(args, " ")
		if !strings.Contains(joined, `-f "$HOME/.tmux.conf"`) {
			t.Errorf("buildCommonRunArgs missing -f \"$HOME/.tmux.conf\": %s", joined)
		}
	})

	t.Run("kubernetes k8sStartCommand", func(t *testing.T) {
		cmd, err := k8sStartCommand(cfg)
		if err != nil {
			t.Fatalf("k8sStartCommand: %v", err)
		}
		if !strings.Contains(cmd, `-f "$HOME/.tmux.conf"`) {
			t.Errorf("k8sStartCommand missing -f \"$HOME/.tmux.conf\": %s", cmd)
		}
	})

	t.Run("cloudrun buildCloudRunInstance", func(t *testing.T) {
		rt, err := NewCloudRunRuntime(&config.CloudRunConfig{
			ProjectID: "test-project", Location: "us-central1",
		})
		if err != nil {
			t.Fatalf("NewCloudRunRuntime: %v", err)
		}
		inst, err := rt.buildCloudRunInstance(cfg, 1000, 1000, nil)
		if err != nil {
			t.Fatalf("buildCloudRunInstance: %v", err)
		}
		if len(inst.Containers) != 1 {
			t.Fatalf("expected 1 container, got %d", len(inst.Containers))
		}
		joined := strings.Join(inst.Containers[0].Args, " ")
		if !strings.Contains(joined, `-f "$HOME/.tmux.conf"`) {
			t.Errorf("buildCloudRunInstance missing -f \"$HOME/.tmux.conf\": %s", joined)
		}
	})

	t.Run("cloudrun-sandbox buildEntrypoint", func(t *testing.T) {
		ep, err := buildEntrypoint(cfg)
		if err != nil {
			t.Fatalf("buildEntrypoint: %v", err)
		}
		joined := strings.Join(ep, " ")
		if !strings.Contains(joined, `-f "$HOME/.tmux.conf"`) {
			t.Errorf("buildEntrypoint missing -f \"$HOME/.tmux.conf\": %s", joined)
		}
	})

	t.Run("substrate buildSubstrateStartCmd", func(t *testing.T) {
		cmd, err := buildSubstrateStartCmd(cfg)
		if err != nil {
			t.Fatalf("buildSubstrateStartCmd: %v", err)
		}
		if !strings.Contains(cmd, `-f "$HOME/.tmux.conf"`) {
			t.Errorf("buildSubstrateStartCmd missing -f \"$HOME/.tmux.conf\": %s", cmd)
		}
	})
}

// setupIsolatedTmux creates a short-path socket directory and a PATH wrapper
// script for `tmux` that pins `-S <socket>` and logs each invocation's argv.
// Using the wrapper lets tests execute the exact shell command produced by
// buildTmuxStartCmd verbatim against a real tmux server.
func setupIsolatedTmux(t *testing.T) (realTmux, socketPath, binDir, argsLog string) {
	t.Helper()
	if goruntime.GOOS == "windows" {
		t.Skip("tmux shell tests require unix")
	}
	var err error
	realTmux, err = exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux not installed on host")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not installed on host")
	}

	// Keep socket path short (Unix sun_path limit is ~104-108 bytes).
	sockDir, err := os.MkdirTemp("", "scion-tmux-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = exec.CommandContext(ctx, realTmux, "-S", filepath.Join(sockDir, "s"), "kill-server").Run()
		_ = os.RemoveAll(sockDir)
	})

	socketPath = filepath.Join(sockDir, "s")
	binDir = filepath.Join(sockDir, "bin")
	argsLog = filepath.Join(sockDir, "tmux-args.log")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("MkdirAll binDir: %v", err)
	}

	wrapper := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" >> %s\nexec %s -S %s \"$@\"\n",
		shellQuote(argsLog), shellQuote(realTmux), shellQuote(socketPath))
	if err := os.WriteFile(filepath.Join(binDir, "tmux"), []byte(wrapper), 0o755); err != nil {
		t.Fatalf("WriteFile tmux wrapper: %v", err)
	}
	return realTmux, socketPath, binDir, argsLog
}

// runBuildTmuxStartCmdDetached executes the exact setup + tmux new-session
// portion of buildTmuxStartCmd (stripping only the foreground attach/poll tail
// so the test can inspect the running session cleanly) under `sh -eu -c`.
func runBuildTmuxStartCmdDetached(t *testing.T, binDir string, extraEnv []string) (stdout, stderr string, err error) {
	t.Helper()
	full := buildTmuxStartCmd("sh -c 'sleep 30'", tmuxPollSession)
	const pollSuffix = "; while tmux has-session -t scion 2>/dev/null; do sleep 2; done"
	if !strings.HasSuffix(full, pollSuffix) {
		t.Fatalf("unexpected tmuxPollSession suffix: %s", full)
	}
	detachedCmd := strings.TrimSuffix(full, pollSuffix)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, "sh", "-eu", "-c", detachedCmd)
	env := []string{
		"PATH=" + binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"TERM=xterm-256color",
	}
	env = append(env, extraEnv...)
	cmd.Env = env

	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err = cmd.Run()
	return outBuf.String(), errBuf.String(), err
}

func tmuxQuery(t *testing.T, realTmux, socketPath string, args ...string) string {
	t.Helper()
	fullArgs := append([]string{"-S", socketPath}, args...)
	out, err := exec.Command(realTmux, fullArgs...).CombinedOutput()
	if err != nil {
		t.Fatalf("tmux %v failed: %v (output: %s)", args, err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out))
}

func TestTmuxConfRealExecution_CustomConfigLoaded(t *testing.T) {
	realTmux, socketPath, binDir, argsLog := setupIsolatedTmux(t)

	homeDir := t.TempDir()
	confPath := filepath.Join(homeDir, ".tmux.conf")
	if err := os.WriteFile(confPath, []byte("set -g prefix C-a\nsetw -g mode-keys vi\n"), 0o644); err != nil {
		t.Fatalf("write .tmux.conf: %v", err)
	}

	// Plant a competing XDG tmux config that default tmux lookup would prefer
	// over ~/.tmux.conf when -f is not passed.
	xdgDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(xdgDir, "tmux"), 0o755); err != nil {
		t.Fatalf("mkdir xdg tmux: %v", err)
	}
	if err := os.WriteFile(filepath.Join(xdgDir, "tmux", "tmux.conf"), []byte("set -g prefix C-z\n"), 0o644); err != nil {
		t.Fatalf("write xdg tmux.conf: %v", err)
	}

	_, stderr, err := runBuildTmuxStartCmdDetached(t, binDir, []string{
		"HOME=" + homeDir,
		"XDG_CONFIG_HOME=" + xdgDir,
	})
	if err != nil {
		t.Fatalf("start command failed: %v (stderr: %s)", err, stderr)
	}

	if got := tmuxQuery(t, realTmux, socketPath, "show-option", "-gv", "prefix"); got != "C-a" {
		t.Errorf("tmux prefix = %q, want %q (custom ~/.tmux.conf not loaded)", got, "C-a")
	}
	if got := tmuxQuery(t, realTmux, socketPath, "show-option", "-gwv", "mode-keys"); got != "vi" {
		t.Errorf("tmux mode-keys = %q, want %q (custom ~/.tmux.conf not loaded)", got, "vi")
	}
	if got := tmuxQuery(t, realTmux, socketPath, "show-option", "-gv", "window-size"); got != "latest" {
		t.Errorf("tmux window-size = %q, want %q", got, "latest")
	}
	windows := tmuxQuery(t, realTmux, socketPath, "list-windows", "-t", "scion", "-F", "#{window_name}")
	if windows != "agent\nshell" {
		t.Errorf("tmux windows = %q, want %q", windows, "agent\nshell")
	}
	loggedArgs, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("read args log: %v", err)
	}
	if !strings.Contains(string(loggedArgs), "-f "+confPath) {
		t.Errorf("tmux args log = %q, want -f %s", string(loggedArgs), confPath)
	}
}

func TestTmuxConfRealExecution_SpaceInHome(t *testing.T) {
	realTmux, socketPath, binDir, _ := setupIsolatedTmux(t)

	homeDir := filepath.Join(t.TempDir(), "agent home")
	if err := os.MkdirAll(homeDir, 0o755); err != nil {
		t.Fatalf("mkdir homeDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(homeDir, ".tmux.conf"), []byte("set -g prefix C-a\n"), 0o644); err != nil {
		t.Fatalf("write .tmux.conf: %v", err)
	}

	_, stderr, err := runBuildTmuxStartCmdDetached(t, binDir, []string{"HOME=" + homeDir})
	if err != nil {
		t.Fatalf("start command with space in HOME failed: %v (stderr: %s)", err, stderr)
	}
	if got := tmuxQuery(t, realTmux, socketPath, "show-option", "-gv", "prefix"); got != "C-a" {
		t.Errorf("tmux prefix = %q, want %q", got, "C-a")
	}
}

func TestTmuxConfRealExecution_MissingConfigFallsBackCleanly(t *testing.T) {
	realTmux, socketPath, binDir, argsLog := setupIsolatedTmux(t)

	emptyHome := t.TempDir()
	_, stderr, err := runBuildTmuxStartCmdDetached(t, binDir, []string{"HOME=" + emptyHome})
	if err != nil {
		t.Fatalf("start command with missing ~/.tmux.conf failed: %v (stderr: %s)", err, stderr)
	}
	if stderr != "" {
		t.Errorf("unexpected stderr with missing ~/.tmux.conf: %q", stderr)
	}

	if got := tmuxQuery(t, realTmux, socketPath, "show-option", "-gv", "prefix"); got != "C-b" {
		t.Errorf("tmux default prefix = %q, want %q", got, "C-b")
	}
	windows := tmuxQuery(t, realTmux, socketPath, "list-windows", "-t", "scion", "-F", "#{window_name}")
	if windows != "agent\nshell" {
		t.Errorf("tmux windows = %q, want %q", windows, "agent\nshell")
	}
	loggedArgs, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("read args log: %v", err)
	}
	if strings.Contains(string(loggedArgs), " -f ") || strings.HasPrefix(string(loggedArgs), "-f ") {
		t.Errorf("tmux should not receive -f when ~/.tmux.conf is absent; got args: %q", string(loggedArgs))
	}
}

func TestTmuxConfRealExecution_UnsetHomeFallsBackCleanly(t *testing.T) {
	realTmux, socketPath, binDir, argsLog := setupIsolatedTmux(t)

	_, stderr, err := runBuildTmuxStartCmdDetached(t, binDir, nil)
	if err != nil {
		t.Fatalf("start command with unset HOME failed: %v (stderr: %s)", err, stderr)
	}
	if stderr != "" {
		t.Errorf("unexpected stderr with unset HOME: %q", stderr)
	}
	windows := tmuxQuery(t, realTmux, socketPath, "list-windows", "-t", "scion", "-F", "#{window_name}")
	if windows != "agent\nshell" {
		t.Errorf("tmux windows = %q, want %q", windows, "agent\nshell")
	}
	loggedArgs, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("read args log: %v", err)
	}
	if strings.Contains(string(loggedArgs), "-f ") {
		t.Errorf("tmux should not receive -f when HOME is unset; got args: %q", string(loggedArgs))
	}
}

func TestTmuxConfRealExecution_UnreadableConfigFallsBackCleanly(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file read permission checks")
	}
	realTmux, socketPath, binDir, argsLog := setupIsolatedTmux(t)

	homeDir := t.TempDir()
	confPath := filepath.Join(homeDir, ".tmux.conf")
	if err := os.WriteFile(confPath, []byte("set -g prefix C-a\n"), 0o000); err != nil {
		t.Fatalf("write unreadable .tmux.conf: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(confPath, 0o644) })

	_, stderr, err := runBuildTmuxStartCmdDetached(t, binDir, []string{"HOME=" + homeDir})
	if err != nil {
		t.Fatalf("start command with unreadable ~/.tmux.conf failed: %v (stderr: %s)", err, stderr)
	}
	if stderr != "" {
		t.Errorf("unexpected stderr with unreadable ~/.tmux.conf: %q", stderr)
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
		t.Errorf("tmux should receive -f /dev/null when ~/.tmux.conf is unreadable; got args: %q", string(loggedArgs))
	}
}

func TestTmuxConfRealExecution_BrokenConfigStillStartsSession(t *testing.T) {
	realTmux, socketPath, binDir, _ := setupIsolatedTmux(t)

	homeDir := t.TempDir()
	confPath := filepath.Join(homeDir, ".tmux.conf")
	if err := os.WriteFile(confPath, []byte("not-a-valid-tmux-command foo bar\n"), 0o644); err != nil {
		t.Fatalf("write broken .tmux.conf: %v", err)
	}

	_, _, err := runBuildTmuxStartCmdDetached(t, binDir, []string{"HOME=" + homeDir})
	if err != nil {
		t.Fatalf("start command aborted on broken ~/.tmux.conf: %v", err)
	}
	windows := tmuxQuery(t, realTmux, socketPath, "list-windows", "-t", "scion", "-F", "#{window_name}")
	if windows != "agent\nshell" {
		t.Errorf("tmux windows = %q, want %q", windows, "agent\nshell")
	}
}

func TestTmuxConfRealExecution_BrokenSymlinkAndDirectoryFallBackCleanly(t *testing.T) {
	for _, tc := range []struct {
		name       string
		setup      func(t *testing.T, confPath string)
		wantDevNul bool
	}{
		{
			name: "broken symlink",
			setup: func(t *testing.T, confPath string) {
				if err := os.Symlink(filepath.Join(filepath.Dir(confPath), "does-not-exist"), confPath); err != nil {
					t.Fatalf("symlink .tmux.conf: %v", err)
				}
			},
			wantDevNul: false,
		},
		{
			name: "directory",
			setup: func(t *testing.T, confPath string) {
				if err := os.Mkdir(confPath, 0o755); err != nil {
					t.Fatalf("mkdir .tmux.conf: %v", err)
				}
			},
			wantDevNul: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			realTmux, socketPath, binDir, argsLog := setupIsolatedTmux(t)

			homeDir := t.TempDir()
			tc.setup(t, filepath.Join(homeDir, ".tmux.conf"))

			_, stderr, err := runBuildTmuxStartCmdDetached(t, binDir, []string{"HOME=" + homeDir})
			if err != nil {
				t.Fatalf("start command with %s ~/.tmux.conf failed: %v (stderr: %s)", tc.name, err, stderr)
			}
			if stderr != "" {
				t.Errorf("unexpected stderr with %s ~/.tmux.conf: %q", tc.name, stderr)
			}
			windows := tmuxQuery(t, realTmux, socketPath, "list-windows", "-t", "scion", "-F", "#{window_name}")
			if windows != "agent\nshell" {
				t.Errorf("tmux windows = %q, want %q", windows, "agent\nshell")
			}
			loggedArgs, err := os.ReadFile(argsLog)
			if err != nil {
				t.Fatalf("read args log: %v", err)
			}
			if tc.wantDevNul {
				if !strings.Contains(string(loggedArgs), "-f /dev/null ") {
					t.Errorf("tmux should receive -f /dev/null for %s ~/.tmux.conf; got args: %q", tc.name, string(loggedArgs))
				}
			} else if strings.Contains(string(loggedArgs), "-f ") {
				t.Errorf("tmux should not receive -f for %s ~/.tmux.conf; got args: %q", tc.name, string(loggedArgs))
			}
		})
	}
}
