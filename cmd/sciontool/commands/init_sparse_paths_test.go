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

package commands

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

func populateMultiDirRepo(t *testing.T, f *checkoutCloneFixture) {
	t.Helper()
	// Enable partial clone filtering on the local bare repo so --filter=blob:none
	// is exercised end-to-end rather than falling back.
	f.runGit(f.bare, "config", "uploadpack.allowFilter", "true")

	files := map[string]string{
		"services/api/main.go": "package api\n",
		"services/web/app.ts":  "export const app = 1;\n",
		"pkg/foo/bar/bar.go":   "package bar\n",
		"docs/guide.md":        "# Guide\n",
	}
	for rel, content := range files {
		full := filepath.Join(f.seed, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f.runGit(f.seed, "add", ".")
	f.runGit(f.seed, "-c", "core.hooksPath="+os.DevNull, "commit", "-q", "-m", "add monorepo dirs")
	f.runGit(f.seed, "push", "-q", f.bare, "main")
}

func readAllRecordedGitCalls(t *testing.T, argvLog string) [][]string {
	t.Helper()
	data, err := os.ReadFile(argvLog)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("read argv log: %v", err)
	}
	var out [][]string
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" {
			continue
		}
		out = append(out, strings.Split(strings.TrimSuffix(line, "\x00"), "\x00"))
	}
	return out
}

func TestGitCloneWorkspace_SparsePathsConeCheckout(t *testing.T) {
	f := newCheckoutCloneFixture(t)
	populateMultiDirRepo(t, f)

	workspace := filepath.Join(f.root, "workspace")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	f.setCommonEnv(t, workspace)
	t.Setenv(api.EnvGitSparsePaths, `["services/api/","pkg/foo/bar","services/api"]`)

	if err := gitCloneWorkspace(0, 0, f.root, false); err != nil {
		t.Fatalf("gitCloneWorkspace: %v", err)
	}

	// Verify git argv passed cone-mode sparse-checkout with "--" and --filter=blob:none on fetch.
	calls := readAllRecordedGitCalls(t, f.argvLog)
	var sawSparseSet, sawBloblessFetch bool
	for _, argv := range calls {
		if slices.Contains(argv, "sparse-checkout") {
			want := []string{"-C", workspace, "sparse-checkout", "set", "--cone", "--", "services/api", "pkg/foo/bar"}
			if slices.Equal(argv, want) {
				sawSparseSet = true
			}
		}
		if slices.Contains(argv, "fetch") && slices.Contains(argv, "--filter=blob:none") {
			sawBloblessFetch = true
		}
	}
	if !sawSparseSet {
		t.Fatalf("expected sparse-checkout set --cone -- invocation in argv log, got %q", calls)
	}
	if !sawBloblessFetch {
		t.Fatalf("expected fetch with --filter=blob:none in argv log, got %q", calls)
	}

	// Root files and requested cone directories must exist.
	for _, mustExist := range []string{
		"README.md",
		"services/api/main.go",
		"pkg/foo/bar/bar.go",
	} {
		if _, err := os.Stat(filepath.Join(workspace, mustExist)); err != nil {
			t.Errorf("expected %s to exist in sparse workspace: %v", mustExist, err)
		}
	}

	// Excluded directories must not be materialized in the working tree.
	for _, mustOmit := range []string{
		"services/web",
		"docs",
	} {
		if _, err := os.Stat(filepath.Join(workspace, mustOmit)); !os.IsNotExist(err) {
			t.Errorf("expected %s to be omitted from sparse workspace, stat err=%v", mustOmit, err)
		}
	}

	// Agent branch scion/test-agent is checked out, and committing + pushing works unchanged.
	runWSGit := func(args ...string) string {
		t.Helper()
		c := exec.Command(f.realGit, append([]string{"-C", workspace}, args...)...)
		c.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+filepath.Join(f.root, "gc"), "GIT_CONFIG_SYSTEM="+os.DevNull)
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	if gotBranch := runWSGit("rev-parse", "--abbrev-ref", "HEAD"); gotBranch != "scion/test-agent" {
		t.Fatalf("branch = %q, want scion/test-agent", gotBranch)
	}

	if err := os.WriteFile(filepath.Join(workspace, "services/api/main.go"), []byte("package api\n// edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runWSGit("add", "services/api/main.go")
	runWSGit("-c", "core.hooksPath="+os.DevNull, "commit", "-m", "edit in sparse cone")
	runWSGit("push", "origin", "scion/test-agent")

	// Confirm the pushed branch exists on the bare remote.
	verifyCmd := exec.Command(f.realGit, "-C", f.bare, "rev-parse", "--verify", "refs/heads/scion/test-agent")
	if out, err := verifyCmd.CombinedOutput(); err != nil {
		t.Fatalf("expected pushed branch scion/test-agent on bare remote: %v\n%s", err, string(out))
	}
}

func TestGitCloneWorkspace_SparsePathsInvalidFailsClosed(t *testing.T) {
	for _, bad := range []string{
		`["-flag"]`,
		`["../escape"]`,
		`["services/*"]`,
		`not-json`,
	} {
		t.Run(bad, func(t *testing.T) {
			f := newCheckoutCloneFixture(t)
			workspace := filepath.Join(f.root, "workspace")
			if err := os.MkdirAll(workspace, 0o755); err != nil {
				t.Fatal(err)
			}
			f.setCommonEnv(t, workspace)
			t.Setenv(api.EnvGitSparsePaths, bad)

			err := gitCloneWorkspace(0, 0, f.root, false)
			if err == nil {
				t.Fatalf("expected error for invalid %s=%q", api.EnvGitSparsePaths, bad)
			}
			if calls := readAllRecordedGitCalls(t, f.argvLog); len(calls) != 0 {
				t.Fatalf("expected zero git invocations on invalid sparse paths, got %q", calls)
			}
		})
	}
}

func TestGitCloneWorkspace_WithoutSparsePathsUnchanged(t *testing.T) {
	f := newCheckoutCloneFixture(t)
	populateMultiDirRepo(t, f)

	workspace := filepath.Join(f.root, "workspace")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	f.setCommonEnv(t, workspace)
	t.Setenv(api.EnvGitSparsePaths, "")

	if err := gitCloneWorkspace(0, 0, f.root, false); err != nil {
		t.Fatalf("gitCloneWorkspace: %v", err)
	}

	calls := readAllRecordedGitCalls(t, f.argvLog)
	for _, argv := range calls {
		if slices.Contains(argv, "sparse-checkout") {
			t.Fatalf("unexpected sparse-checkout call when %s is unset: %q", api.EnvGitSparsePaths, argv)
		}
		if slices.Contains(argv, "--filter=blob:none") {
			t.Fatalf("unexpected --filter=blob:none when %s is unset: %q", api.EnvGitSparsePaths, argv)
		}
	}
	for _, mustExist := range []string{"README.md", "services/api/main.go", "services/web/app.ts", "docs/guide.md"} {
		if _, err := os.Stat(filepath.Join(workspace, mustExist)); err != nil {
			t.Errorf("expected %s to exist in full workspace: %v", mustExist, err)
		}
	}
}

func TestIsPartialCloneFilterUnsupported(t *testing.T) {
	yes := []string{
		"warning: filtering not recognized by server, ignoring",
		"fatal: the remote end does not support --filter",
		"error: server does not support filter=blob:none",
		"fatal: --filter is not supported by this repository",
		"fatal: unsupported filter spec",
	}
	for _, s := range yes {
		if !isPartialCloneFilterUnsupported(s) {
			t.Errorf("isPartialCloneFilterUnsupported(%q) = false, want true", s)
		}
	}
	no := []string{
		"",
		"fatal: Authentication failed for 'https://example.com/org/repo.git'",
		"fatal: couldn't find remote ref main",
		"fatal: repository not found",
	}
	for _, s := range no {
		if isPartialCloneFilterUnsupported(s) {
			t.Errorf("isPartialCloneFilterUnsupported(%q) = true, want false", s)
		}
	}
}

func TestGitCloneWorkspace_SparsePathsFallbackWhenUploadpackFilterDisabled(t *testing.T) {
	f := newCheckoutCloneFixture(t)
	populateMultiDirRepo(t, f)
	// Explicitly disable server-side uploadpack filter support on the bare repo.
	f.runGit(f.bare, "config", "uploadpack.allowFilter", "false")

	workspace := filepath.Join(f.root, "workspace")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	f.setCommonEnv(t, workspace)
	t.Setenv(api.EnvGitSparsePaths, `["services/api"]`)

	if err := gitCloneWorkspace(0, 0, f.root, false); err != nil {
		t.Fatalf("gitCloneWorkspace with uploadpack.allowFilter=false failed: %v", err)
	}

	// Sparse working tree is still exact: root + services/api present, others omitted.
	for _, mustExist := range []string{"README.md", "services/api/main.go"} {
		if _, err := os.Stat(filepath.Join(workspace, mustExist)); err != nil {
			t.Errorf("expected %s to exist: %v", mustExist, err)
		}
	}
	for _, mustOmit := range []string{"services/web", "pkg", "docs"} {
		if _, err := os.Stat(filepath.Join(workspace, mustOmit)); !os.IsNotExist(err) {
			t.Errorf("expected %s to be omitted, stat err=%v", mustOmit, err)
		}
	}
}

func TestGitCloneWorkspace_SparsePathsFallbackWhenRemoteRejectsFilter(t *testing.T) {
	f := newCheckoutCloneFixture(t)
	populateMultiDirRepo(t, f)

	// Wrap git so any fetch carrying --filter=blob:none fails hard with a
	// server-unsupported error, simulating a strict remote that exits non-zero.
	rejectBin := filepath.Join(f.root, "reject-filter-bin")
	if err := os.MkdirAll(rejectBin, 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n" +
		"for a in \"$@\"; do if [ \"$a\" = 'checkout--worker' ]; then exec '" + f.realGit + "' \"$@\"; fi; done\n" +
		"{\n" +
		"  for a in \"$@\"; do printf '%s\\000' \"$a\"; done\n" +
		"  printf '\\n'\n" +
		"} >> '" + f.argvLog + "'\n" +
		"for a in \"$@\"; do\n" +
		"  if [ \"$a\" = '--filter=blob:none' ]; then\n" +
		"    echo 'fatal: the remote end does not support --filter' >&2\n" +
		"    exit 128\n" +
		"  fi\n" +
		"done\n" +
		"exec '" + f.realGit + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(rejectBin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	workspace := filepath.Join(f.root, "workspace")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	f.setCommonEnv(t, workspace)
	origResolve := resolveGitForInit
	resolveGitForInit = func(string) (string, error) { return filepath.Join(rejectBin, "git"), nil }
	t.Cleanup(func() { resolveGitForInit = origResolve })
	t.Setenv(api.EnvGitSparsePaths, `["services/api","pkg/foo/bar"]`)

	if err := gitCloneWorkspace(0, 0, f.root, false); err != nil {
		t.Fatalf("gitCloneWorkspace should fall back when remote rejects --filter=blob:none: %v", err)
	}

	calls := readAllRecordedGitCalls(t, f.argvLog)
	var sawFilteredFetch, sawUnfilteredRetry bool
	for _, argv := range calls {
		if slices.Contains(argv, "fetch") {
			if slices.Contains(argv, "--filter=blob:none") {
				sawFilteredFetch = true
			} else {
				sawUnfilteredRetry = true
			}
		}
	}
	if !sawFilteredFetch || !sawUnfilteredRetry {
		t.Fatalf("expected filtered fetch followed by unfiltered retry, got %q", calls)
	}

	for _, mustExist := range []string{"README.md", "services/api/main.go", "pkg/foo/bar/bar.go"} {
		if _, err := os.Stat(filepath.Join(workspace, mustExist)); err != nil {
			t.Errorf("expected %s to exist after fallback: %v", mustExist, err)
		}
	}
	for _, mustOmit := range []string{"services/web", "docs"} {
		if _, err := os.Stat(filepath.Join(workspace, mustOmit)); !os.IsNotExist(err) {
			t.Errorf("expected %s to be omitted after fallback, stat err=%v", mustOmit, err)
		}
	}
}
