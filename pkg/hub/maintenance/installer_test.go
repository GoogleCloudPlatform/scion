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

package maintenance

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func symlinkOpts(root string) DetectOptions {
	return DetectOptions{
		InstallRoot: root,
		Executable: func() (string, error) {
			return filepath.Join(root, "current", "scion"), nil
		},
		Runner: &fakeRunner{},
		Signal: func() error { return errors.New("signal not expected") },
		GOOS:   "linux",
	}.withDefaults()
}

// fakeRunner records commands and answers `sudo -n -l <argv>` from allowed.
type fakeRunner struct {
	mu      sync.Mutex
	allowed map[string]bool // joined argv after "sudo -n -l"
	runs    []string
	starts  []string
	failRun map[string]error // joined full command → error
	block   map[string]bool  // joined full command → block until ctx is done
}

func (f *fakeRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	cmd := strings.Join(append([]string{name}, args...), " ")
	f.runs = append(f.runs, cmd)
	if f.block[cmd] {
		f.mu.Unlock()
		<-ctx.Done()
		return nil, ctx.Err()
	}
	defer f.mu.Unlock()
	if err := f.failRun[cmd]; err != nil {
		return []byte("boom"), err
	}
	if name == "sudo" && len(args) >= 2 && args[0] == "-n" && args[1] == "-l" {
		if f.allowed[strings.Join(args[2:], " ")] {
			return []byte("/usr/bin/" + strings.Join(args[2:], " ")), nil
		}
		return []byte("Sorry, user scion is not allowed"), errors.New("exit status 1")
	}
	return nil, nil
}

func (f *fakeRunner) Start(name string, args ...string) (<-chan error, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts = append(f.starts, strings.Join(append([]string{name}, args...), " "))
	// Started commands keep "running" (the restart is under way).
	return make(chan error, 1), nil
}

func sudoOpts(t *testing.T, allowed ...string) (DetectOptions, *fakeRunner) {
	t.Helper()
	repo := t.TempDir()
	staged := filepath.Join(repo, SudoStagingName)
	r := &fakeRunner{allowed: map[string]bool{}}
	for _, a := range allowed {
		a = strings.ReplaceAll(a, "$REPO/"+SudoStagingName, staged)
		a = strings.ReplaceAll(a, "$REPO", repo)
		r.allowed[a] = true
	}
	return DetectOptions{
		InstallRoot: filepath.Join(t.TempDir(), "no-opt-scion"),
		RepoPath:    repo,
		Runner:      r,
		Executable:  func() (string, error) { return "/usr/local/bin/scion", nil },
		GOOS:        "linux",
	}.withDefaults(), r
}

const (
	ruleInstall   = "install -m 755 $REPO/scion.rebuild /usr/local/bin/scion"
	ruleNoBlock   = "systemctl restart --no-block scion-hub"
	rulePlain     = "systemctl restart scion-hub"
	ruleNoBlockTk = "sudo -n systemctl restart --no-block scion-hub"
	rulePlainTk   = "sudo -n systemctl restart scion-hub"
)

func TestDetect(t *testing.T) {
	ctx := context.Background()

	t.Run("sudo-install when repo path and rules", func(t *testing.T) {
		opts, _ := sudoOpts(t, ruleInstall, rulePlain)
		inst := Detect(ctx, opts)
		if inst.Name() != StrategySudoInstall || !inst.Status().Supported {
			t.Fatalf("Detect = %s %+v", inst.Name(), inst.Status())
		}
	})

	t.Run("no repo path is not sudo-install, even with blanket sudo", func(t *testing.T) {
		opts, r := sudoOpts(t)
		opts.RepoPath = ""
		// Blanket sudo: every sudo -l query succeeds.
		r.allowed = nil
		blanket := &blanketRunner{}
		opts.Runner = blanket
		inst := Detect(ctx, opts)
		st := inst.Status()
		if inst.Name() != StrategyUnsupported || st.Supported {
			t.Fatalf("Detect = %s %+v", inst.Name(), st)
		}
		if blanket.calls != 0 {
			t.Fatalf("sudo consulted without a repo path: %d calls", blanket.calls)
		}
		if st.MigrateHint == "" || !strings.Contains(st.Reason, "no maintenance repo path") {
			t.Fatalf("status = %+v", st)
		}
	})

	t.Run("unsupported reports reasons and hint", func(t *testing.T) {
		opts, _ := sudoOpts(t, rulePlain)
		inst := Detect(ctx, opts)
		st := inst.Status()
		if st.Strategy != StrategyUnsupported || st.Supported {
			t.Fatalf("status = %+v", st)
		}
		if !strings.Contains(st.Reason, "symlink layout:") || !strings.Contains(st.Reason, "sudo-install:") {
			t.Fatalf("reason = %q", st.Reason)
		}
		if st.MigrateHint != MigrateLayoutHint {
			t.Fatalf("hint = %q", st.MigrateHint)
		}
		err := inst.Preflight(ctx)
		if !errors.Is(err, ErrInstallerUnsupported) || !strings.Contains(err.Error(), "migrate-layout") {
			t.Fatalf("Preflight = %v", err)
		}
		if _, err := inst.Stage(ctx, "x", "y"); err == nil {
			t.Fatal("Stage succeeded")
		}
		if inst.Activate(ctx, "x") == nil || inst.Restart(ctx) == nil || inst.Retained() != nil {
			t.Fatal("unsupported installer allowed an action")
		}
	})

	t.Run("non-linux", func(t *testing.T) {
		// Detect returns unsupported for a non-linux GOOS before looking at
		// the layout, so no install tree (or symlink) is needed.
		for _, goos := range []string{"darwin", "windows"} {
			opts := symlinkOpts(t.TempDir())
			opts.GOOS = goos
			if inst := Detect(ctx, opts); inst.Name() != StrategyUnsupported {
				t.Fatalf("Detect on %s = %s", goos, inst.Name())
			}
		}
	})
}

// blanketRunner allows every sudo command, like google-sudoers.
type blanketRunner struct{ calls int }

func (b *blanketRunner) Run(context.Context, string, ...string) ([]byte, error) {
	b.calls++
	return nil, nil
}
func (b *blanketRunner) Start(string, ...string) (<-chan error, error) {
	b.calls++
	return make(chan error), nil
}
