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
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// installLayout builds <root>/releases/<tag>/scion for each tag and points
// current at the first one. It returns the root.
func installLayout(t *testing.T, tags ...string) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "opt-scion")
	for _, tag := range tags {
		dir := filepath.Join(root, "releases", tag)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "scion"), []byte("bin "+tag), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if len(tags) > 0 {
		if err := os.Symlink(filepath.Join("releases", tags[0]), filepath.Join(root, "current")); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func writeBin(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "scion")
	if err := os.WriteFile(p, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSudoInstaller_PreflightAndRestart(t *testing.T) {
	ctx := context.Background()

	t.Run("both restart rules prefers --no-block", func(t *testing.T) {
		opts, r := sudoOpts(t, ruleInstall, ruleNoBlock, rulePlain)
		inst := newSudoInstaller(opts)
		if err := inst.Preflight(ctx); err != nil {
			t.Fatalf("Preflight: %v", err)
		}
		if err := inst.Restart(ctx); err != nil {
			t.Fatalf("Restart: %v", err)
		}
		if got := r.runs[len(r.runs)-1]; got != ruleNoBlockTk {
			t.Fatalf("restart ran %q, want %q", got, ruleNoBlockTk)
		}
		if len(r.starts) != 0 {
			t.Fatalf("unexpected Start: %v", r.starts)
		}
	})

	t.Run("plain rule only falls back to plain restart", func(t *testing.T) {
		opts, r := sudoOpts(t, ruleInstall, rulePlain)
		inst := newSudoInstaller(opts)
		inst.restartGrace = 10 * time.Millisecond
		if err := inst.Preflight(ctx); err != nil {
			t.Fatalf("Preflight: %v", err)
		}
		if err := inst.Restart(ctx); err != nil {
			t.Fatalf("Restart: %v", err)
		}
		if len(r.starts) != 1 || r.starts[0] != rulePlainTk {
			t.Fatalf("starts = %v, want [%q]", r.starts, rulePlainTk)
		}
	})

	// The plain restart is judged on real exit results: sudo is mapped to a
	// shell script run by ExecRunner, so Wait returns genuine
	// *exec.ExitErrors.
	plainRestart := func(t *testing.T, script string) error {
		t.Helper()
		opts, r := sudoOpts(t, ruleInstall, rulePlain)
		inst := newSudoInstaller(opts)
		if err := inst.Preflight(ctx); err != nil {
			t.Fatal(err)
		}
		inst.restartGrace = 5 * time.Second
		inst.runner = shellStartRunner{fakeRunner: r, script: script}
		return inst.Restart(ctx)
	}

	t.Run("plain restart exiting non-zero fails Restart", func(t *testing.T) {
		if err := plainRestart(t, "exit 1"); err == nil || !strings.Contains(err.Error(), "exit status 1") {
			t.Fatalf("Restart = %v, want the child's exit status", err)
		}
	})

	t.Run("plain restart killed by the unit stop is under way", func(t *testing.T) {
		// systemd's control-group kill SIGTERMs the sudo/systemctl child
		// together with the hub.
		if err := plainRestart(t, "kill -TERM $$; sleep 5"); err != nil {
			t.Fatalf("Restart = %v, want nil for a signal-terminated child", err)
		}
	})

	t.Run("plain restart exiting cleanly", func(t *testing.T) {
		if err := plainRestart(t, "exit 0"); err != nil {
			t.Fatalf("Restart = %v", err)
		}
	})

	t.Run("plain restart killed by custom KillSignal is under way", func(t *testing.T) {
		// Plain restart preserves signal-agnostic unit-stop semantics so units
		// with a custom KillSignal= (e.g. SIGINT) still count as under way.
		if err := plainRestart(t, "kill -INT $$; sleep 5"); err != nil {
			t.Fatalf("Restart = %v, want nil for a signal-terminated plain restart child", err)
		}
	})

	noBlockRestart := func(t *testing.T, rctx context.Context, script string) error {
		t.Helper()
		opts, r := sudoOpts(t, ruleInstall, ruleNoBlock, rulePlain)
		inst := newSudoInstaller(opts)
		if err := inst.Preflight(ctx); err != nil {
			t.Fatal(err)
		}
		inst.runner = shellRunRunner{fakeRunner: r, script: script}
		return inst.Restart(rctx)
	}

	t.Run("no-block restart killed by the unit stop is under way", func(t *testing.T) {
		// Even with --no-block, systemd begins stopping the service's cgroup as
		// soon as the D-Bus RestartUnit call is accepted, sending SIGTERM to the
		// sudo/systemctl child before it exits 0 (ptone/scion#7185).
		if err := noBlockRestart(t, ctx, "kill -TERM $$"); err != nil {
			t.Fatalf("Restart = %v, want nil for a SIGTERM-terminated child", err)
		}
	})

	t.Run("no-block restart exiting non-zero fails Restart", func(t *testing.T) {
		err := noBlockRestart(t, ctx, "echo 'Unit scion-hub.service not found.' >&2; exit 5")
		if err == nil || !strings.Contains(err.Error(), "Unit scion-hub.service not found.") {
			t.Fatalf("Restart = %v, want systemctl stderr in error", err)
		}
	})

	t.Run("no-block restart killed by SIGKILL fails Restart", func(t *testing.T) {
		if err := noBlockRestart(t, ctx, "kill -KILL $$"); err == nil {
			t.Fatal("Restart = nil, want error for SIGKILL")
		}
	})

	t.Run("no-block restart killed by non-SIGTERM signal fails Restart", func(t *testing.T) {
		if err := noBlockRestart(t, ctx, "kill -INT $$"); err == nil {
			t.Fatal("Restart = nil, want error for non-SIGTERM signal")
		}
	})

	t.Run("no-block restart hitting deadline fails Restart", func(t *testing.T) {
		tctx, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
		defer cancel()
		if err := noBlockRestart(t, tctx, "exec sleep 5"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Restart = %v, want deadline exceeded", err)
		}
	})

	t.Run("hung sudo install hits the deadline", func(t *testing.T) {
		opts, r := sudoOpts(t, ruleInstall, ruleNoBlock)
		inst := newSudoInstaller(opts)
		staged, err := inst.Stage(ctx, "nightly-20261023", writeBin(t, "x"))
		if err != nil {
			t.Fatal(err)
		}
		r.block = map[string]bool{"sudo -n install -m 755 " + staged + " /usr/local/bin/scion": true}
		tctx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
		defer cancel()
		if err := inst.Activate(tctx, staged); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Activate = %v, want deadline exceeded", err)
		}
	})

	t.Run("missing install rule", func(t *testing.T) {
		opts, _ := sudoOpts(t, ruleNoBlock, rulePlain)
		err := newSudoInstaller(opts).Preflight(ctx)
		if err == nil || !strings.Contains(err.Error(), "install -m 755") {
			t.Fatalf("Preflight = %v, want missing install rule", err)
		}
	})

	t.Run("missing restart rules", func(t *testing.T) {
		opts, _ := sudoOpts(t, ruleInstall)
		err := newSudoInstaller(opts).Preflight(ctx)
		if err == nil || !strings.Contains(err.Error(), "systemctl restart") {
			t.Fatalf("Preflight = %v, want missing restart rule", err)
		}
	})

	t.Run("preflight only lists, never runs", func(t *testing.T) {
		opts, r := sudoOpts(t, ruleInstall, ruleNoBlock)
		if err := newSudoInstaller(opts).Preflight(ctx); err != nil {
			t.Fatal(err)
		}
		for _, c := range r.runs {
			if !strings.HasPrefix(c, "sudo -n -l ") {
				t.Fatalf("Preflight ran %q", c)
			}
		}
	})
}

func TestSudoInstaller_StageActivate(t *testing.T) {
	ctx := context.Background()
	opts, r := sudoOpts(t, ruleInstall, ruleNoBlock)
	inst := newSudoInstaller(opts)
	staged, err := inst.Stage(ctx, "nightly-20261023", writeBin(t, "new"))
	if err != nil {
		t.Fatalf("Stage: %v", err)
	}
	if want := filepath.Join(opts.RepoPath, SudoStagingName); staged != want {
		t.Fatalf("staged = %q, want %q", staged, want)
	}
	if got, _ := os.ReadFile(staged); string(got) != "new" {
		t.Fatalf("staged content = %q", got)
	}
	if err := inst.Activate(ctx, staged); err != nil {
		t.Fatalf("Activate: %v", err)
	}
	want := "sudo -n install -m 755 " + staged + " /usr/local/bin/scion"
	if got := r.runs[len(r.runs)-1]; got != want {
		t.Fatalf("Activate ran %q, want %q", got, want)
	}
	for _, c := range r.runs {
		if strings.Contains(c, " cp ") {
			t.Fatalf("unexpected backup copy: %q", c)
		}
	}
	if err := inst.Activate(ctx, "/tmp/other"); err == nil {
		t.Fatal("Activate accepted a path other than the staging file")
	}

	r.failRun = map[string]error{want: errors.New("exit status 1")}
	if err := inst.Activate(ctx, staged); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("Activate failure = %v, want output in error", err)
	}
}

func TestSudoInstaller_WrapperRule(t *testing.T) {
	ctx := context.Background()

	t.Run("prefers wrapper when both wrapper and legacy rules exist", func(t *testing.T) {
		opts, r := sudoOpts(t, SudoInstallWrapperPath, ruleInstall, ruleNoBlock)
		inst := newSudoInstaller(opts)
		inst.wrapperSrc = filepath.Join(opts.RepoPath, SudoStagingName)
		inst.wrapperDest = opts.BinaryDest

		if err := inst.Preflight(ctx); err != nil {
			t.Fatalf("Preflight: %v", err)
		}
		staged, err := inst.Stage(ctx, "nightly-20261023", writeBin(t, "new"))
		if err != nil {
			t.Fatalf("Stage: %v", err)
		}
		if err := inst.Activate(ctx, staged); err != nil {
			t.Fatalf("Activate: %v", err)
		}
		want := "sudo -n " + SudoInstallWrapperPath
		if got := r.runs[len(r.runs)-1]; got != want {
			t.Fatalf("Activate ran %q, want %q", got, want)
		}
	})

	t.Run("wrapper rule alone passes preflight and activates", func(t *testing.T) {
		opts, r := sudoOpts(t, SudoInstallWrapperPath, ruleNoBlock)
		inst := newSudoInstaller(opts)
		inst.wrapperSrc = filepath.Join(opts.RepoPath, SudoStagingName)
		inst.wrapperDest = opts.BinaryDest

		if err := inst.Preflight(ctx); err != nil {
			t.Fatalf("Preflight: %v", err)
		}
		staged, err := inst.Stage(ctx, "nightly-20261023", writeBin(t, "new"))
		if err != nil {
			t.Fatalf("Stage: %v", err)
		}
		if err := inst.Activate(ctx, staged); err != nil {
			t.Fatalf("Activate: %v", err)
		}
		want := "sudo -n " + SudoInstallWrapperPath
		if got := r.runs[len(r.runs)-1]; got != want {
			t.Fatalf("Activate ran %q, want %q", got, want)
		}
	})

	t.Run("falls back to legacy install rule when wrapper rule is absent", func(t *testing.T) {
		opts, r := sudoOpts(t, ruleInstall, ruleNoBlock)
		inst := newSudoInstaller(opts)
		inst.wrapperSrc = filepath.Join(opts.RepoPath, SudoStagingName)
		inst.wrapperDest = opts.BinaryDest

		if err := inst.Preflight(ctx); err != nil {
			t.Fatalf("Preflight: %v", err)
		}
		staged, err := inst.Stage(ctx, "nightly-20261023", writeBin(t, "new"))
		if err != nil {
			t.Fatalf("Stage: %v", err)
		}
		if err := inst.Activate(ctx, staged); err != nil {
			t.Fatalf("Activate: %v", err)
		}
		want := "sudo -n install -m 755 " + staged + " /usr/local/bin/scion"
		if got := r.runs[len(r.runs)-1]; got != want {
			t.Fatalf("Activate ran %q, want %q", got, want)
		}
	})

	t.Run("reports both rules when neither wrapper nor legacy rule exists", func(t *testing.T) {
		opts, _ := sudoOpts(t, ruleNoBlock)
		inst := newSudoInstaller(opts)
		inst.wrapperSrc = filepath.Join(opts.RepoPath, SudoStagingName)
		inst.wrapperDest = opts.BinaryDest

		err := inst.Preflight(ctx)
		if err == nil || !strings.Contains(err.Error(), SudoInstallWrapperPath) || !strings.Contains(err.Error(), "install -m 755") {
			t.Fatalf("Preflight = %v, want error naming both wrapper and legacy install rules", err)
		}
	})
}

func TestDetect_SymlinkFirst(t *testing.T) {
	ctx := context.Background()
	root := installLayout(t, "nightly-20261022")
	opts := symlinkOpts(root)
	opts.RepoPath = t.TempDir()
	inst := Detect(ctx, opts)
	if inst.Name() != StrategySymlink || !inst.Status().Supported {
		t.Fatalf("Detect = %s %+v", inst.Name(), inst.Status())
	}
	if r := opts.Runner.(*fakeRunner); len(r.runs) != 0 {
		t.Fatalf("sudo consulted although symlink layout works: %v", r.runs)
	}
}

func TestDetect_SudoInstall(t *testing.T) {
	ctx := context.Background()
	opts, _ := sudoOpts(t, ruleInstall, rulePlain)
	inst := Detect(ctx, opts)
	if inst.Name() != StrategySudoInstall || !inst.Status().Supported {
		t.Fatalf("Detect = %s %+v", inst.Name(), inst.Status())
	}
}

// shellStartRunner is a fakeRunner whose started commands are replaced by
// `sh -c script`, run for real so the exit result is a genuine exec error.
type shellStartRunner struct {
	*fakeRunner
	script string
}

func (r shellStartRunner) Start(name string, args ...string) (<-chan error, error) {
	_, _ = r.fakeRunner.Start(name, args...)
	return ExecRunner{}.Start("sh", "-c", r.script)
}

// shellRunRunner is a fakeRunner whose `sudo -n systemctl ...` Run calls
// execute `sh -c script` for real so the exit result is a genuine
// *exec.ExitError, while `sudo -n -l` and `sudo -n install` stay faked.
type shellRunRunner struct {
	*fakeRunner
	script string
}

func (r shellRunRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if name == "sudo" && len(args) >= 2 && args[0] == "-n" && args[1] == "systemctl" {
		r.mu.Lock()
		r.runs = append(r.runs, strings.Join(append([]string{name}, args...), " "))
		r.mu.Unlock()
		return ExecRunner{}.Run(ctx, "sh", "-c", r.script)
	}
	return r.fakeRunner.Run(ctx, name, args...)
}
