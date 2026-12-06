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

// These tests run git and create symlinks; the seed check reads files with a
// unix-only no-follow open.
//go:build unix

package util

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// seedLayersGitTimeout and seedLayersGitWaitDelay bound every git command run
// by seedLayersRepo so a hung git child or a descendant holding stdout/stderr
// open fails fast instead of blocking until the CI watchdog. Overridden in tests.
var (
	seedLayersGitTimeout   = 30 * time.Second
	seedLayersGitWaitDelay = 5 * time.Second
)

// runSeedLayersGit runs git for test fixture setup with a per-command timeout,
// WaitDelay, null stdin (os/exec connects nil Stdin to os.DevNull), HostGitArgs
// pins plus gc.auto=0, and a scrubbed environment with terminal prompts off.
func runSeedLayersGit(ctx context.Context, dir string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, seedLayersGitTimeout)
	defer cancel()
	full := append(append(HostGitArgs(), "-c", "gc.auto=0"), args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Dir = dir
	cmd.Stdin = nil // os/exec attaches os.DevNull
	cmd.WaitDelay = seedLayersGitWaitDelay
	env := HostGitEnv(os.Environ())
	for _, kv := range [][2]string{
		{"GIT_CONFIG_GLOBAL", os.DevNull},
		{"GIT_CONFIG_NOSYSTEM", "1"},
		{"GIT_TERMINAL_PROMPT", "0"},
		{"GIT_AUTHOR_NAME", "t"},
		{"GIT_AUTHOR_EMAIL", "t@example.com"},
		{"GIT_COMMITTER_NAME", "t"},
		{"GIT_COMMITTER_EMAIL", "t@example.com"},
	} {
		env = setEnvValue(env, kv[0], kv[1])
	}
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(err, ctxErr) {
			return out, fmt.Errorf("git %v: %w: %w", args, ctxErr, err)
		}
		return out, fmt.Errorf("git %v: %w", args, err)
	}
	return out, nil
}

// seedLayersRepo makes a repository with one commit and a linked worktree, and
// returns its common dir, the worktree path and the worktree's admin name.
func seedLayersRepo(t *testing.T) (commonDir, worktree, adminName string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	run := func(dir string, args ...string) {
		t.Helper()
		if out, err := runSeedLayersGit(t.Context(), dir, args...); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
	}
	run(root, "init", "-q", "-b", "main", repo)
	if err := os.WriteFile(filepath.Join(repo, "f"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(repo, "add", "f")
	run(repo, "commit", "-q", "-m", "init")
	worktree = filepath.Join(root, "wt")
	run(repo, "worktree", "add", "-q", "-b", "agent-x", worktree)
	commonDir = filepath.Join(repo, ".git")
	name, ok := TrustedWorktreeAdminName(commonDir, worktree)
	if !ok {
		t.Fatal("fixture: worktree admin name does not resolve")
	}
	return commonDir, worktree, name
}

func writeLayer(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCheckSeedRepoConfigLayers_CleanPasses(t *testing.T) {
	commonDir, _, name := seedLayersRepo(t)
	// A key the redactor drops is exempt in .git/config, as on the seed path.
	f, err := os.OpenFile(filepath.Join(commonDir, "config"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("[credential]\n\thelper = store\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	writeLayer(t, filepath.Join(commonDir, "config.worktree"), "[core]\n\tsparseCheckout = true\n")
	for _, admin := range []string{"", name} {
		if err := CheckSeedRepoConfigLayers(context.Background(), commonDir, admin, false); err != nil {
			t.Errorf("admin %q: clean layers refused: %v", admin, err)
		}
	}
}

// A refused, pin-only or dropped key in either config.worktree layer
// refuses, naming the key and the layer, never the value.
func TestCheckSeedRepoConfigLayers_LayerKeysRefuse(t *testing.T) {
	for _, tc := range []struct {
		name, line, key string
		own             bool
	}{
		{"common refused key", "[core]\n\tsshCommand = ssh -i /tmp/layermarker-q1\n", "core.sshcommand", false},
		{"common pin-only key", "[core]\n\thooksPath = /tmp/layermarker-q1\n", "core.hookspath", false},
		{"common dropped key", "[credential]\n\thelper = /tmp/layermarker-q1\n", "credential.helper", false},
		{"own refused key", "[core]\n\tsshCommand = ssh -i /tmp/layermarker-q1\n", "core.sshcommand", true},
		{"own pin-only key", "[core]\n\tfsmonitor = /tmp/layermarker-q1\n", "core.fsmonitor", true},
		{"own dropped key", "[http]\n\textraHeader = Authorization: layermarker-q1\n", "http.extraheader", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			commonDir, _, name := seedLayersRepo(t)
			path, layer := filepath.Join(commonDir, "config.worktree"), seedLayerCommonWorktree
			if tc.own {
				path, layer = filepath.Join(commonDir, "worktrees", name, "config.worktree"), seedLayerOwnWorktree
			}
			writeLayer(t, path, tc.line)
			err := CheckSeedRepoConfigLayers(context.Background(), commonDir, name, false)
			var refused *RepoConfigRefusedError
			if !errors.As(err, &refused) {
				t.Fatalf("error = %v, want *RepoConfigRefusedError", err)
			}
			if refused.Key != tc.key || refused.Layer != layer || !refused.Seeded {
				t.Errorf("refusal = key %q layer %q seeded %v; want %q, %q, true", refused.Key, refused.Layer, refused.Seeded, tc.key, layer)
			}
			msg := err.Error()
			if strings.Contains(msg, "layermarker-q1") || !strings.Contains(msg, "(in "+layer+")") {
				t.Errorf("error must name the layer and not the value: %s", msg)
			}
			if !strings.Contains(msg, "remove it from the git config file that sets it (in "+layer+")") || strings.Contains(msg, ".git/config") || strings.Contains(msg, "global") {
				t.Errorf("error must give the remedy for its own layer: %s", msg)
			}
		})
	}
}

// The layers are checked whether or not extensions.worktreeConfig is set
// (it is not set in the fixture), and an include in .git/config refuses before
// git runs.
func TestCheckSeedRepoConfigLayers_IncludeInConfigRefusesFirst(t *testing.T) {
	commonDir, _, name := seedLayersRepo(t)
	f, err := os.OpenFile(filepath.Join(commonDir, "config"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("[include]\n\tpath = /nonexistent/includemarker-q2\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	err = CheckSeedRepoConfigLayers(context.Background(), commonDir, name, false)
	var refused *RepoConfigRefusedError
	if !errors.As(err, &refused) || refused.Reason != "an include directive" || refused.Layer != "" {
		t.Fatalf("error = %v, want an include refusal in .git/config", err)
	}
	if strings.Contains(err.Error(), "includemarker-q2") {
		t.Errorf("error leaks the include path: %s", err)
	}
}

// A layer that is a symlink, or not a regular file, fails closed.
func TestCheckSeedRepoConfigLayers_NonRegularLayerFailsClosed(t *testing.T) {
	commonDir, _, name := seedLayersRepo(t)
	target := filepath.Join(t.TempDir(), "elsewhere")
	writeLayer(t, target, "[core]\n\tsparseCheckout = true\n")
	if err := os.Symlink(target, filepath.Join(commonDir, "worktrees", name, "config.worktree")); err != nil {
		t.Fatal(err)
	}
	if err := CheckSeedRepoConfigLayers(context.Background(), commonDir, name, false); err == nil {
		t.Fatal("a symlinked config.worktree was accepted")
	}
}

// A root-level .git/commondir or .git/gitdir refuses the seed with the file
// remedy and no host path: Dir is empty and the repository path is not printed.
func TestCheckSeedRepoConfigLayers_RootRedirectFileRefuses(t *testing.T) {
	for _, name := range []string{"commondir", "gitdir"} {
		t.Run(name, func(t *testing.T) {
			commonDir, _, adminName := seedLayersRepo(t)
			writeLayer(t, filepath.Join(commonDir, name), "../elsewhere\n")
			err := CheckSeedRepoConfigLayers(context.Background(), commonDir, adminName, false)
			var refused *RepoConfigRefusedError
			if !errors.As(err, &refused) {
				t.Fatalf("error = %v, want *RepoConfigRefusedError", err)
			}
			if !refused.Seeded || refused.Dir != "" || refused.Key != ".git/"+name {
				t.Errorf("refusal = seeded %v dir %q key %q; want true, \"\", .git/%s", refused.Seeded, refused.Dir, refused.Key, name)
			}
			msg := err.Error()
			if !strings.Contains(msg, "remove that file from the repository's .git directory") {
				t.Errorf("refusal lacks the file remedy: %s", msg)
			}
			for _, bad := range []string{filepath.Dir(commonDir), "global", "config file"} {
				if strings.Contains(msg, bad) {
					t.Errorf("refusal mentions %q: %s", bad, msg)
				}
			}
		})
	}
}

// A key git resolves but the parsed set lacks (a parser differential, made here
// by a reader that drops one key) refuses through the cross-check.
func TestCheckSeedRepoConfigLayers_ParserDifferentialRefuses(t *testing.T) {
	commonDir, _, name := seedLayersRepo(t)
	writeLayer(t, filepath.Join(commonDir, "config.worktree"), "[core]\n\tsparseCheckout = true\n")
	// git reads config.worktree only with extensions.worktreeConfig set.
	f, err := os.OpenFile(filepath.Join(commonDir, "config"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("[extensions]\n\tworktreeConfig = true\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	// The real reader passes.
	if err := CheckSeedRepoConfigLayers(context.Background(), commonDir, "", false); err != nil {
		t.Fatalf("baseline refused: %v", err)
	}
	dropping := func(path, label string) ([]gitConfigVar, error) {
		vars, err := readSeedConfigLayer(path, label)
		if label != seedLayerCommonWorktree {
			return vars, err
		}
		var kept []gitConfigVar
		for _, v := range vars {
			if v.Key() != "core.sparsecheckout" {
				kept = append(kept, v)
			}
		}
		return kept, err
	}
	err = checkSeedRepoConfigLayers(context.Background(), commonDir, "", false, dropping)
	var refused *RepoConfigRefusedError
	if !errors.As(err, &refused) || !strings.Contains(refused.Reason, "read differently") || refused.Key != "core.sparsecheckout" || !refused.Seeded {
		t.Fatalf("error = %v, want a seeded cross-check refusal for core.sparsecheckout", err)
	}
	// The differing key may come from any layer, so the remedy names them all.
	if msg := err.Error(); !strings.Contains(msg, "remove it from the git config file that sets it (in .git/config or a config.worktree)") || strings.Contains(msg, "global") {
		t.Errorf("cross-check refusal lacks the combined-layer remedy: %s", msg)
	}
	_ = name
}

// Refused keys in different layers are reported together, and git is not run
// while any key is refused: a reader that also makes the parsed set differ
// from git (which the cross-check would refuse) still yields the key list,
// with the note that the git checks are still to run.
func TestCheckSeedRepoConfigLayers_JoinsLayersWithoutRunningGit(t *testing.T) {
	commonDir, _, name := seedLayersRepo(t)
	f, err := os.OpenFile(filepath.Join(commonDir, "config"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("[core]\n\teditor = vi-layermarker-j1\n\tsparseCheckout = true\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	writeLayer(t, filepath.Join(commonDir, "worktrees", name, "config.worktree"), "[core]\n\tpager = less-layermarker-j2\n")
	dropping := func(path, label string) ([]gitConfigVar, error) {
		vars, err := readSeedConfigLayer(path, label)
		var kept []gitConfigVar
		for _, v := range vars {
			if v.Key() != "core.sparsecheckout" {
				kept = append(kept, v)
			}
		}
		return kept, err
	}
	err = checkSeedRepoConfigLayers(context.Background(), commonDir, name, false, dropping)
	var many *RepoConfigRefusals
	if !errors.As(err, &many) {
		t.Fatalf("error = %v, want *RepoConfigRefusals (no cross-check while keys are refused)", err)
	}
	if len(many.Refusals) != 2 || many.Refusals[0].Key != "core.editor" || many.Refusals[0].Layer != "" ||
		many.Refusals[1].Key != "core.pager" || many.Refusals[1].Layer != seedLayerOwnWorktree || !many.GitChecksPending {
		t.Fatalf("refusals = %+v, want core.editor in .git/config then core.pager in the own config.worktree, git checks pending", many.Refusals)
	}
	msg := err.Error()
	if strings.Contains(msg, "layermarker-j") || strings.Contains(msg, "read differently") {
		t.Errorf("text leaks a value or reports the cross-check: %s", msg)
	}
	if !strings.Contains(msg, "core.pager (a command or hook-location setting, never given to agents): remove each from the git config file that sets it, in "+seedLayerOwnWorktree+".") || !strings.HasSuffix(msg, refusalsGitChecksNote) {
		t.Errorf("text lacks the per-layer remedy or the note: %s", msg)
	}
}

func seedFakeScriptOnPath(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func killRecordedPID(t *testing.T, pidFile string) {
	t.Helper()
	t.Cleanup(func() {
		data, err := os.ReadFile(pidFile)
		if err != nil {
			return
		}
		var pid int
		if _, err := fmt.Sscanf(strings.TrimSpace(string(data)), "%d", &pid); err != nil || pid <= 0 {
			return
		}
		if p, err := os.FindProcess(pid); err == nil {
			_ = p.Kill()
		}
	})
}

func overrideDuration(t *testing.T, target *time.Duration, d time.Duration) {
	t.Helper()
	orig := *target
	*target = d
	t.Cleanup(func() { *target = orig })
}

func holdPipeScript(pidFile string) string {
	return "#!/bin/sh\nsleep 30 &\necho $! > '" + pidFile + "'\nexit 0\n"
}

func TestSeedLayersGit_TimeoutFailsFast(t *testing.T) {
	overrideDuration(t, &seedLayersGitTimeout, 150*time.Millisecond)
	seedFakeScriptOnPath(t, "#!/bin/sh\nexec sleep 30\n")
	start := time.Now()
	_, err := runSeedLayersGit(t.Context(), t.TempDir(), "status")
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("runSeedLayersGit took %v, want fast failure on timeout", elapsed)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want context.DeadlineExceeded", err)
	}
}

func TestSeedLayersGit_WaitDelayBoundsHeldPipes(t *testing.T) {
	overrideDuration(t, &seedLayersGitWaitDelay, 150*time.Millisecond)
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "hold.pid")
	killRecordedPID(t, pidFile)
	seedFakeScriptOnPath(t, holdPipeScript(pidFile))
	start := time.Now()
	_, err := runSeedLayersGit(t.Context(), dir, "status")
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("runSeedLayersGit took %v, want fast failure on WaitDelay", elapsed)
	}
	if !errors.Is(err, exec.ErrWaitDelay) {
		t.Fatalf("error = %v, want exec.ErrWaitDelay", err)
	}
}

func TestSeedLayersGit_HardensEnvAndArgs(t *testing.T) {
	t.Setenv("GIT_DIR", "/bogus-git-dir")
	t.Setenv("GIT_CONFIG_PARAMETERS", "'core.hooksPath=/tmp/evil'")
	t.Setenv("GIT_TERMINAL_PROMPT", "1")
	t.Setenv("GIT_EDITOR", "vi")
	seedFakeScriptOnPath(t, "#!/bin/sh\nprintf 'GIT_DIR=%s\\nGIT_CONFIG_PARAMETERS=%s\\nGIT_TERMINAL_PROMPT=%s\\nGIT_EDITOR=%s\\nGIT_CONFIG_GLOBAL=%s\\nGIT_CONFIG_NOSYSTEM=%s\\nARGV=%s\\n' \"$GIT_DIR\" \"$GIT_CONFIG_PARAMETERS\" \"$GIT_TERMINAL_PROMPT\" \"$GIT_EDITOR\" \"$GIT_CONFIG_GLOBAL\" \"$GIT_CONFIG_NOSYSTEM\" \"$*\"\n")
	out, err := runSeedLayersGit(t.Context(), t.TempDir(), "init", "-q")
	if err != nil {
		t.Fatalf("runSeedLayersGit: %v\n%s", err, out)
	}
	got := string(out)
	for _, want := range []string{
		"GIT_DIR=\n",
		"GIT_CONFIG_PARAMETERS=\n",
		"GIT_TERMINAL_PROMPT=0\n",
		"GIT_EDITOR=\n",
		"GIT_CONFIG_GLOBAL=" + os.DevNull + "\n",
		"GIT_CONFIG_NOSYSTEM=1\n",
		"ARGV=" + strings.Join(append(HostGitArgs(), "-c", "gc.auto=0", "init", "-q"), " ") + "\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q\nfull output:\n%s", want, got)
		}
	}
}

func TestCheckSeedRepoConfigLayers_CrossCheckTimeoutAndWaitDelay(t *testing.T) {
	t.Run("default timeout on unbounded context", func(t *testing.T) {
		commonDir, _, _ := seedLayersRepo(t)
		overrideDuration(t, &hostGitCheckTimeout, 150*time.Millisecond)
		seedFakeScriptOnPath(t, "#!/bin/sh\nexec sleep 30\n")
		start := time.Now()
		err := CheckSeedRepoConfigLayers(context.Background(), commonDir, "", false)
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("took %v, want fast failure on timeout", elapsed)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want context.DeadlineExceeded", err)
		}
	})
	t.Run("caller deadline respected", func(t *testing.T) {
		commonDir, _, _ := seedLayersRepo(t)
		seedFakeScriptOnPath(t, "#!/bin/sh\nexec sleep 30\n")
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		start := time.Now()
		err := CheckSeedRepoConfigLayers(ctx, commonDir, "", false)
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("took %v, want fast failure on caller deadline", elapsed)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want context.DeadlineExceeded", err)
		}
	})
	t.Run("waitdelay bounds held stdout pipe", func(t *testing.T) {
		commonDir, _, _ := seedLayersRepo(t)
		overrideDuration(t, &hostGitCheckWaitDelay, 150*time.Millisecond)
		pidFile := filepath.Join(t.TempDir(), "hold.pid")
		killRecordedPID(t, pidFile)
		seedFakeScriptOnPath(t, holdPipeScript(pidFile))
		start := time.Now()
		err := CheckSeedRepoConfigLayers(context.Background(), commonDir, "", false)
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("took %v, want fast failure on WaitDelay", elapsed)
		}
		if !errors.Is(err, exec.ErrWaitDelay) {
			t.Fatalf("error = %v, want exec.ErrWaitDelay", err)
		}
	})
}

func TestCheckSeedSubmodules_GitlinksTimeoutAndWaitDelay(t *testing.T) {
	t.Run("default timeout on unbounded context", func(t *testing.T) {
		commonDir, _, _ := seedLayersRepo(t)
		overrideDuration(t, &hostGitCheckTimeout, 150*time.Millisecond)
		seedFakeScriptOnPath(t, "#!/bin/sh\nexec sleep 30\n")
		start := time.Now()
		err := CheckSeedSubmodules(context.Background(), commonDir, filepath.Dir(commonDir), "")
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("took %v, want fast failure on timeout", elapsed)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want context.DeadlineExceeded", err)
		}
	})
	t.Run("waitdelay bounds held stdout pipe", func(t *testing.T) {
		commonDir, _, _ := seedLayersRepo(t)
		overrideDuration(t, &hostGitCheckWaitDelay, 150*time.Millisecond)
		pidFile := filepath.Join(t.TempDir(), "hold.pid")
		killRecordedPID(t, pidFile)
		seedFakeScriptOnPath(t, holdPipeScript(pidFile))
		start := time.Now()
		err := CheckSeedSubmodules(context.Background(), commonDir, filepath.Dir(commonDir), "")
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("took %v, want fast failure on WaitDelay", elapsed)
		}
		if !errors.Is(err, exec.ErrWaitDelay) {
			t.Fatalf("error = %v, want exec.ErrWaitDelay", err)
		}
	})
}

func TestReadFilterPins_TimeoutAndWaitDelay(t *testing.T) {
	t.Run("default timeout on unbounded context", func(t *testing.T) {
		commonDir, _, _ := seedLayersRepo(t)
		overrideDuration(t, &hostGitCheckTimeout, 150*time.Millisecond)
		seedFakeScriptOnPath(t, "#!/bin/sh\nexec sleep 30\n")
		start := time.Now()
		_, err := readFilterPins(context.Background(), commonDir, HostGitArgs(), HostGitEnv(os.Environ()))
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("took %v, want fast failure on timeout", elapsed)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want context.DeadlineExceeded", err)
		}
	})
	t.Run("waitdelay bounds held stdout pipe", func(t *testing.T) {
		commonDir, _, _ := seedLayersRepo(t)
		overrideDuration(t, &hostGitCheckWaitDelay, 150*time.Millisecond)
		pidFile := filepath.Join(t.TempDir(), "hold.pid")
		killRecordedPID(t, pidFile)
		seedFakeScriptOnPath(t, holdPipeScript(pidFile))
		start := time.Now()
		_, err := readFilterPins(context.Background(), commonDir, HostGitArgs(), HostGitEnv(os.Environ()))
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("took %v, want fast failure on WaitDelay", elapsed)
		}
		if !errors.Is(err, exec.ErrWaitDelay) {
			t.Fatalf("error = %v, want exec.ErrWaitDelay", err)
		}
	})
}
