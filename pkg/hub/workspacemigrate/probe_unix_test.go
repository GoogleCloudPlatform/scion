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

package workspacemigrate

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

type stubGitProbe struct {
	remoteRes    RemoteProbeResult
	remoteErr    error
	wsStatus     WorkspaceGitStatus
	wsErr        error
	lastInput    RemoteProbeInput
	inspectCalls int
}

func (p *stubGitProbe) ProbeRemote(_ context.Context, in RemoteProbeInput) (RemoteProbeResult, error) {
	p.lastInput = in
	return p.remoteRes, p.remoteErr
}

func (p *stubGitProbe) InspectWorkspace(_ context.Context, _ string) (WorkspaceGitStatus, error) {
	p.inspectCalls++
	return p.wsStatus, p.wsErr
}

func runTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestParseLsRemoteOutput(t *testing.T) {
	cases := []struct {
		name       string
		stdout     string
		reqBranch  string
		wantBranch string
		wantExists bool
	}{
		{
			name: "symref HEAD resolves custom default branch",
			stdout: "ref: refs/heads/develop\tHEAD\n" +
				"1111111111111111111111111111111111111111\tHEAD\n",
			reqBranch:  "",
			wantBranch: "develop",
			wantExists: true,
		},
		{
			name:       "unborn HEAD on empty remote has branch_missing",
			stdout:     "ref: refs/heads/main\tHEAD\n",
			reqBranch:  "",
			wantBranch: "main",
			wantExists: false,
		},
		{
			name: "detached HEAD falls back to main when present",
			stdout: "1111111111111111111111111111111111111111\tHEAD\n" +
				"1111111111111111111111111111111111111111\trefs/heads/main\n",
			reqBranch:  "",
			wantBranch: "main",
			wantExists: true,
		},
		{
			name: "explicit branch found",
			stdout: "ref: refs/heads/main\tHEAD\n" +
				"1111111111111111111111111111111111111111\tHEAD\n" +
				"2222222222222222222222222222222222222222\trefs/heads/release\n",
			reqBranch:  "release",
			wantBranch: "release",
			wantExists: true,
		},
		{
			name: "explicit branch missing",
			stdout: "ref: refs/heads/main\tHEAD\n" +
				"1111111111111111111111111111111111111111\tHEAD\n",
			reqBranch:  "nonexistent",
			wantBranch: "nonexistent",
			wantExists: false,
		},
		{
			name: "flag-like symref HEAD is rejected and falls back to main",
			stdout: "ref: refs/heads/--upload-pack=evil\tHEAD\n" +
				"1111111111111111111111111111111111111111\tHEAD\n" +
				"1111111111111111111111111111111111111111\trefs/heads/main\n",
			reqBranch:  "",
			wantBranch: "main",
			wantExists: true,
		},
		{
			name: "non-ASCII UTF-8 symref HEAD is rejected and falls back to main",
			stdout: "ref: refs/heads/feature/café\tHEAD\n" +
				"1111111111111111111111111111111111111111\tHEAD\n" +
				"1111111111111111111111111111111111111111\trefs/heads/main\n",
			reqBranch:  "",
			wantBranch: "main",
			wantExists: true,
		},
		{
			name: "non-ASCII UTF-8 symref HEAD without main falls back to missing main",
			stdout: "ref: refs/heads/feature/café\tHEAD\n" +
				"1111111111111111111111111111111111111111\tHEAD\n",
			reqBranch:  "",
			wantBranch: "main",
			wantExists: false,
		},
		{
			name: "reserved HEAD symref is rejected and falls back to main",
			stdout: "ref: refs/heads/HEAD\tHEAD\n" +
				"1111111111111111111111111111111111111111\tHEAD\n" +
				"1111111111111111111111111111111111111111\trefs/heads/main\n",
			reqBranch:  "",
			wantBranch: "main",
			wantExists: true,
		},
		{
			name: "40-char hex symref is rejected and falls back to main",
			stdout: "ref: refs/heads/0123456789abcdef0123456789abcdef01234567\tHEAD\n" +
				"1111111111111111111111111111111111111111\tHEAD\n" +
				"1111111111111111111111111111111111111111\trefs/heads/main\n",
			reqBranch:  "",
			wantBranch: "main",
			wantExists: true,
		},
		{
			name: "dot-prefixed component symref is rejected and falls back to main",
			stdout: "ref: refs/heads/a/.b\tHEAD\n" +
				"1111111111111111111111111111111111111111\tHEAD\n" +
				"1111111111111111111111111111111111111111\trefs/heads/main\n",
			reqBranch:  "",
			wantBranch: "main",
			wantExists: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseLsRemoteOutput(tc.stdout, tc.reqBranch)
			if !got.Reachable {
				t.Fatalf("Reachable = false, want true")
			}
			if got.ResolvedBranch != tc.wantBranch || got.BranchExists != tc.wantExists {
				t.Fatalf("got (branch=%q, exists=%v), want (%q, %v)", got.ResolvedBranch, got.BranchExists, tc.wantBranch, tc.wantExists)
			}
		})
	}
}

func TestRunLsRemote_LocalBareRepo(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not installed")
	}
	ctx := context.Background()
	tmp := t.TempDir()

	// Create a local bare repo whose HEAD points to refs/heads/develop.
	bareDir := filepath.Join(tmp, "remote.git")
	if err := os.MkdirAll(bareDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, bareDir, "init", "--bare", "-b", "develop")

	seedDir := filepath.Join(tmp, "seed")
	if err := os.MkdirAll(seedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, seedDir, "init", "-b", "develop")
	if err := os.WriteFile(filepath.Join(seedDir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, seedDir, "add", "README.md")
	runTestGit(t, seedDir, "commit", "-m", "initial commit")
	runTestGit(t, seedDir, "remote", "add", "origin", "file://"+bareDir)
	runTestGit(t, seedDir, "push", "-u", "origin", "develop")

	bareURL := "file://" + bareDir
	remote := util.NewHostGitRemoteWithProvider(bareURL, "", "")

	// 1. Omitted branch resolves HEAD -> develop.
	res, err := RunLsRemote(ctx, remote, bareURL, "", nil, nil)
	if err != nil {
		t.Fatalf("RunLsRemote omitted branch: %v", err)
	}
	if !res.Reachable || !res.BranchExists || res.ResolvedBranch != "develop" {
		t.Fatalf("omitted branch result = %+v, want reachable/exists/develop", res)
	}

	// 2. Missing branch -> Reachable=true, BranchExists=false.
	res, err = RunLsRemote(ctx, remote, bareURL, "no-such-branch", nil, nil)
	if err != nil {
		t.Fatalf("RunLsRemote missing branch: %v", err)
	}
	if !res.Reachable || res.BranchExists || res.ResolvedBranch != "no-such-branch" {
		t.Fatalf("missing branch result = %+v, want reachable/!exists/no-such-branch", res)
	}

	// 3. Empty bare repo -> Reachable=true, BranchExists=false.
	emptyBare := filepath.Join(tmp, "empty.git")
	if err := os.MkdirAll(emptyBare, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, emptyBare, "init", "--bare", "-b", "main")
	emptyURL := "file://" + emptyBare
	res, err = RunLsRemote(ctx, util.NewHostGitRemoteWithProvider(emptyURL, "", ""), emptyURL, "", nil, nil)
	if err != nil {
		t.Fatalf("RunLsRemote empty repo: %v", err)
	}
	if !res.Reachable || res.BranchExists {
		t.Fatalf("empty repo result = %+v, want reachable/!exists", res)
	}

	// 4. Unreachable remote -> Reachable=false.
	missingURL := "file://" + filepath.Join(tmp, "does-not-exist.git")
	res, err = RunLsRemote(ctx, util.NewHostGitRemoteWithProvider(missingURL, "", ""), missingURL, "main", nil, nil)
	if err != nil {
		t.Fatalf("RunLsRemote unreachable: %v", err)
	}
	if res.Reachable {
		t.Fatalf("unreachable result = %+v, want !Reachable", res)
	}
}

func TestInspectWorkspaceGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not installed")
	}
	ctx := context.Background()
	tmp := t.TempDir()

	// Non-git directory -> IsGitRepo=false.
	nonGit := filepath.Join(tmp, "plain")
	if err := os.MkdirAll(nonGit, 0o755); err != nil {
		t.Fatal(err)
	}
	st, err := InspectWorkspaceGit(ctx, nonGit)
	if err != nil || st.IsGitRepo {
		t.Fatalf("non-git status = (%+v, %v), want !IsGitRepo", st, err)
	}

	// Bare remote + clone.
	bareDir := filepath.Join(tmp, "remote.git")
	if err := os.MkdirAll(bareDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, bareDir, "init", "--bare", "-b", "main")

	wsDir := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, wsDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(wsDir, "tracked.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, wsDir, "add", "tracked.txt")
	runTestGit(t, wsDir, "commit", "-m", "c1")
	runTestGit(t, wsDir, "remote", "add", "origin", "file://"+bareDir)
	runTestGit(t, wsDir, "push", "-u", "origin", "main")

	// Clean clone -> 0 dirty, 0 unpushed.
	st, err = InspectWorkspaceGit(ctx, wsDir)
	if err != nil || !st.IsGitRepo || st.UncommittedChanges != 0 || st.UnpushedCommits != 0 {
		t.Fatalf("clean workspace status = (%+v, %v), want 0/0", st, err)
	}

	// Add 2 unpushed commits + 1 modified file + 1 untracked file.
	for _, msg := range []string{"local-1", "local-2"} {
		if err := os.WriteFile(filepath.Join(wsDir, "tracked.txt"), []byte(msg+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runTestGit(t, wsDir, "add", "tracked.txt")
		runTestGit(t, wsDir, "commit", "-m", msg)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "tracked.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "untracked.txt"), []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err = InspectWorkspaceGit(ctx, wsDir)
	if err != nil || !st.IsGitRepo || st.UncommittedChanges != 2 || st.UnpushedCommits != 2 {
		t.Fatalf("dirty/unpushed status = (%+v, %v), want IsGitRepo=true dirty=2 unpushed=2", st, err)
	}
}

func TestService_GitSharedProjectAndProbeOutcomes(t *testing.T) {
	ctx := context.Background()
	ms := newMemStore()
	tmp := t.TempDir()
	svc, proj, _ := makeTestService(t, ms, tmp, false, nil)

	// Configure project as a git shared-workspace project.
	proj.GitRemote = "github.com/org/repo"
	proj.Labels[store.LabelWorkspaceMode] = store.WorkspaceModeShared
	proj.Labels[store.LabelCloneURL] = "https://github.com/org/repo.git"
	wsDir := filepath.Join(tmp, "projects", proj.ID, "workspace")
	if err := os.MkdirAll(filepath.Join(wsDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, ".git", "HEAD"), []byte("ref: refs/heads/develop\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ag := &store.Agent{
		ID: uuid.New().String(), Slug: "git-ag", ProjectID: proj.ID,
		Phase: string(state.PhaseStopped),
		AppliedConfig: &store.AgentAppliedConfig{
			Workspace: wsDir,
			Branch:    "develop",
		},
	}
	ms.agents[ag.ID] = ag

	// 1. Mismatched gitRemote blocks with remote_invalid.
	probe := &stubGitProbe{
		remoteRes: RemoteProbeResult{Reachable: true, BranchExists: true, ResolvedBranch: "develop"},
	}
	svc.deps.GitProbe = probe
	res, err := svc.Start(ctx, proj, "u1", Request{
		TargetMode: "clone-per-agent",
		GitRemote:  "https://github.com/other/repo",
	})
	if !errors.Is(err, ErrPreflightBlocked) || res.Preflight.BlockCode != CheckRemoteInvalid {
		t.Fatalf("mismatched remote: err=%v code=%q, want remote_invalid", err, res.Preflight.BlockCode)
	}

	// 2. Unreachable remote blocks with remote_unreachable.
	probe.remoteRes = RemoteProbeResult{Reachable: false, Detail: "connection refused"}
	res, err = svc.Start(ctx, proj, "u1", Request{TargetMode: "clone-per-agent"})
	if !errors.Is(err, ErrPreflightBlocked) || res.Preflight.BlockCode != CheckRemoteUnreachable {
		t.Fatalf("unreachable remote: err=%v code=%q, want remote_unreachable", err, res.Preflight.BlockCode)
	}

	// 3. Branch missing blocks with branch_missing.
	probe.remoteRes = RemoteProbeResult{Reachable: true, BranchExists: false, ResolvedBranch: "nope"}
	res, err = svc.Start(ctx, proj, "u1", Request{TargetMode: "clone-per-agent", DefaultBranch: "nope"})
	if !errors.Is(err, ErrPreflightBlocked) || res.Preflight.BlockCode != CheckBranchMissing {
		t.Fatalf("branch missing: err=%v code=%q, want branch_missing", err, res.Preflight.BlockCode)
	}

	// 4. Credentials unverified warns instead of blocking.
	probe.remoteRes = RemoteProbeResult{CredentialsUnverified: true, ResolvedBranch: "main"}
	probe.wsStatus = WorkspaceGitStatus{IsGitRepo: true, UncommittedChanges: 3, UnpushedCommits: 1}
	dry, err := svc.DryRun(ctx, proj, "u1", Request{TargetMode: "clone-per-agent", DryRun: true})
	if err != nil {
		t.Fatalf("DryRun credentials_unverified: %v", err)
	}
	seen := map[string]CheckStatus{}
	for _, c := range dry.Preflight {
		seen[c.Check] = c.Status
		if c.Status == CheckStatusBlock {
			t.Fatalf("unexpected block in credentials_unverified dryRun: %+v", c)
		}
	}
	if seen[CheckCredentialsUnverified] != CheckStatusWarn ||
		seen[CheckUncommittedChanges] != CheckStatusWarn ||
		seen[CheckUnpushedCommits] != CheckStatusWarn {
		t.Fatalf("expected warns (credentials_unverified, uncommitted_changes, unpushed_commits), got %+v", seen)
	}

	// 5. Reachable remote with omitted gitRemote and omitted defaultBranch resolves
	//    HEAD -> develop, preserves .git and files in orig-workspace, and rewrites agent.
	probe.remoteRes = RemoteProbeResult{Reachable: true, BranchExists: true, ResolvedBranch: "develop"}
	res, err = svc.Start(ctx, proj, "u1", Request{TargetMode: "clone-per-agent"})
	if err != nil {
		t.Fatalf("Start git shared happy path: %v", err)
	}
	if res.Migration.State != store.WorkspaceMigrationStateCompleted {
		t.Fatalf("state = %q, want completed (%s)", res.Migration.State, res.Migration.ErrorDetail)
	}
	if res.Migration.DefaultBranch != "develop" {
		t.Fatalf("resolved DefaultBranch = %q, want develop", res.Migration.DefaultBranch)
	}
	destHead := filepath.Join(tmp, "projects", proj.ID, "shared-dirs", "orig-workspace", ".git", "HEAD")
	if b, err := os.ReadFile(destHead); err != nil || strings.TrimSpace(string(b)) != "ref: refs/heads/develop" {
		t.Fatalf("orig-workspace/.git/HEAD = (%q, %v)", string(b), err)
	}
	if ag.AppliedConfig.Workspace != "" || ag.AppliedConfig.Branch != "" ||
		ag.AppliedConfig.GitClone == nil || ag.AppliedConfig.GitClone.Branch != "develop" {
		t.Fatalf("agent AppliedConfig not rewritten to develop: %+v", ag.AppliedConfig)
	}
}

func TestInspectWorkspaceGit_HostileRepoRefusedWithoutExecution(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not installed")
	}
	ctx := context.Background()
	tmp := t.TempDir()

	wsDir := filepath.Join(tmp, "hostile-ws")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, wsDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(wsDir, "README.md"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, wsDir, "add", "README.md")
	runTestGit(t, wsDir, "commit", "-m", "init")

	// Write a canary executable and configure core.fsmonitor + core.hooksPath
	// directly in .git/config.
	marker := filepath.Join(tmp, "pwned.marker")
	canary := filepath.Join(tmp, "canary.sh")
	if err := os.WriteFile(canary, []byte("#!/bin/sh\ntouch '"+marker+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	hooksDir := filepath.Join(tmp, "hooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(wsDir, ".git", "config")
	f, err := os.OpenFile(cfgPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, wErr := f.WriteString("\n[core]\n\tfsmonitor = " + canary + "\n\thooksPath = " + hooksDir + "\n")
	_ = f.Close()
	if wErr != nil {
		t.Fatal(wErr)
	}

	st, err := InspectWorkspaceGit(ctx, wsDir)
	if err != nil {
		t.Fatalf("InspectWorkspaceGit returned error: %v", err)
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("hostile core.fsmonitor executed (marker exists, statErr=%v)", statErr)
	}
	if !st.IsGitRepo {
		t.Fatalf("IsGitRepo = false, want true")
	}
	if st.InspectSkippedReason == "" {
		t.Fatalf("InspectSkippedReason = empty, want policy refusal reason so caller emits a warn")
	}

	// Verify Service.DryRun on a git shared project surfaces CheckWorkspaceGitInspectSkipped as a warn.
	ms := newMemStore()
	svcTmp := t.TempDir()
	svc, proj, _ := makeTestService(t, ms, svcTmp, false, nil)
	proj.GitRemote = "github.com/org/repo"
	proj.Labels[store.LabelWorkspaceMode] = store.WorkspaceModeShared
	svc.deps.GitProbe = &stubGitProbe{
		remoteRes: RemoteProbeResult{Reachable: true, BranchExists: true, ResolvedBranch: "main"},
		wsStatus:  st,
	}
	dry, err := svc.DryRun(ctx, proj, "u1", Request{
		TargetMode: "clone-per-agent",
		DryRun:     true,
	})
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	foundSkipWarn := false
	for _, c := range dry.Preflight {
		if c.Check == CheckWorkspaceGitInspectSkipped && c.Status == CheckStatusWarn {
			foundSkipWarn = true
		}
	}
	if !foundSkipWarn {
		t.Fatalf("expected %q warn in preflight, got %+v", CheckWorkspaceGitInspectSkipped, dry.Preflight)
	}
}

func TestIsSchemelessCanonicalRemote(t *testing.T) {
	cases := []struct {
		raw  string
		want bool
	}{
		{"github.com/org/repo", true},
		{"git.example.com:8443/org/repo", true},
		{"https://github.com/org/repo", false},
		{"ssh://git@github.com/org/repo.git", false},
		{"git@github.com:org/repo.git", false},
	}
	for _, tc := range cases {
		if got := isSchemelessCanonicalRemote(tc.raw); got != tc.want {
			t.Errorf("isSchemelessCanonicalRemote(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
}

func TestInspectWorkspaceGit_RejectsGitdirFileAndSymlinkWithoutPathLeak(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not installed")
	}
	ctx := context.Background()
	tmp := t.TempDir()

	// Create a valid foreign git repo with a dirty file and local commit.
	foreignRepo := filepath.Join(tmp, "foreign-tenant-repo")
	if err := os.MkdirAll(foreignRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, foreignRepo, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(foreignRepo, "secret.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, foreignRepo, "add", "secret.txt")
	runTestGit(t, foreignRepo, "commit", "-m", "foreign commit")
	if err := os.WriteFile(filepath.Join(foreignRepo, "dirty.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	foreignGitDir := filepath.Join(foreignRepo, ".git")

	cases := []struct {
		name  string
		setup func(wsDir string)
	}{
		{
			name: "gitdir file pointing outside workspace",
			setup: func(wsDir string) {
				if err := os.WriteFile(filepath.Join(wsDir, ".git"), []byte("gitdir: "+foreignGitDir+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "symlink pointing outside workspace",
			setup: func(wsDir string) {
				if err := os.Symlink(foreignGitDir, filepath.Join(wsDir, ".git")); err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wsDir := filepath.Join(tmp, strings.ReplaceAll(tc.name, " ", "-"))
			if err := os.MkdirAll(wsDir, 0o755); err != nil {
				t.Fatal(err)
			}
			tc.setup(wsDir)

			st, err := InspectWorkspaceGit(ctx, wsDir)
			if err != nil {
				t.Fatalf("InspectWorkspaceGit err: %v", err)
			}
			if !st.IsGitRepo {
				t.Fatalf("IsGitRepo = false, want true")
			}
			if st.UncommittedChanges != 0 || st.UnpushedCommits != 0 {
				t.Fatalf("must not read counts from foreign repo: got dirty=%d unpushed=%d", st.UncommittedChanges, st.UnpushedCommits)
			}
			if st.InspectSkippedReason == "" {
				t.Fatalf("InspectSkippedReason = empty, want path-free skip reason")
			}
			if strings.Contains(st.InspectSkippedReason, "/") {
				t.Fatalf("InspectSkippedReason leaked a path: %q", st.InspectSkippedReason)
			}

			// Verify PreflightCheck.Detail also contains no absolute host path.
			ms := newMemStore()
			svc, proj, _ := makeTestService(t, ms, t.TempDir(), false, nil)
			proj.GitRemote = "github.com/org/repo"
			proj.Labels[store.LabelWorkspaceMode] = store.WorkspaceModeShared
			svc.deps.GitProbe = &stubGitProbe{
				remoteRes: RemoteProbeResult{Reachable: true, BranchExists: true, ResolvedBranch: "main"},
				wsStatus:  st,
			}
			dry, err := svc.DryRun(ctx, proj, "u1", Request{
				TargetMode: "clone-per-agent",
				DryRun:     true,
			})
			if err != nil {
				t.Fatalf("DryRun: %v", err)
			}
			found := false
			for _, c := range dry.Preflight {
				if c.Check == CheckWorkspaceGitInspectSkipped {
					found = true
					if c.Status != CheckStatusWarn {
						t.Fatalf("status = %q, want warn", c.Status)
					}
					if strings.Contains(c.Detail, "/") {
						t.Fatalf("PreflightCheck.Detail leaked a host path: %q", c.Detail)
					}
				}
			}
			if !found {
				t.Fatalf("expected %q warn in preflight, got %+v", CheckWorkspaceGitInspectSkipped, dry.Preflight)
			}
		})
	}
}

func TestWorkspaceInspectHostGitOptions_SetsSafeDirectory(t *testing.T) {
	resolved := "/var/lib/scion/projects/p1/workspace"
	opts := workspaceInspectHostGitOptions(resolved)
	want := "safe.directory=" + resolved
	found := false
	for _, cfg := range opts.Config {
		if cfg == want {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("opts.Config = %v, want %q", opts.Config, want)
	}
}

func TestSanitizeLsRemoteError_FixedCategoriesNoRawLeak(t *testing.T) {
	cases := []struct {
		name   string
		stderr string
		runErr error
		want   string
	}{
		{
			name:   "GitLab banner plus auth failure maps to authentication failed",
			stderr: "remote: HTTP Basic: Access denied.\nfatal: Authentication failed for 'https://gitlab.internal:8443/org/repo.git/'\n",
			want:   "authentication failed",
		},
		{
			name:   "SSH permission denied with temp key path maps to authentication failed",
			stderr: "Warning: Identity file /tmp/scion-ssh-key-12345 not accessible\nPermission denied (publickey).\n",
			want:   "authentication failed",
		},
		{
			name:   "repository not found maps to repository or branch not found",
			stderr: "remote: Repository not found.\nfatal: repository 'https://github.com/org/missing.git/' not found\n",
			want:   "repository or branch not found",
		},
		{
			name:   "connection refused with internal IP maps to remote unreachable",
			stderr: "fatal: unable to access 'https://10.0.0.5:8443/org/repo.git/': Failed to connect to 10.0.0.5 port 8443: Connection refused\n",
			want:   "remote unreachable",
		},
		{
			name:   "timeout error maps to remote unreachable",
			runErr: context.DeadlineExceeded,
			want:   "remote unreachable",
		},
		{
			name:   "unknown error with host path maps to ls-remote failed without leaking path",
			runErr: errors.New("exec failed in /var/lib/scion/tmp/probe-123"),
			want:   "ls-remote failed",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := sanitizeLsRemoteError([]byte(tc.stderr), tc.runErr)
			if got != tc.want {
				t.Fatalf("sanitizeLsRemoteError = %q, want %q", got, tc.want)
			}
			for _, forbidden := range []string{"/", "http", "10.0.0.5", "/tmp", "/var", "gitlab.internal"} {
				if strings.Contains(strings.ToLower(got), forbidden) {
					t.Fatalf("sanitizeLsRemoteError leaked %q in %q", forbidden, got)
				}
			}
		})
	}

	// Verify boundStderr retains the full multi-line stderr for internal classification.
	multi := []byte("remote: HTTP Basic: Access denied.\nfatal: Authentication failed for 'https://gitlab.com/org/repo.git/'\n")
	full := boundStderr(multi, maxProbeStderrBytes)
	if !strings.Contains(full, "HTTP Basic: Access denied") || !strings.Contains(full, "Authentication failed") {
		t.Fatalf("boundStderr lost lines: %q", full)
	}
}

func TestService_WorkspaceGitInspectGatedByProjectModeAndActiveAgents(t *testing.T) {
	ctx := context.Background()

	// (a) Non-git project: InspectWorkspace must never be called, and warn is emitted.
	ms := newMemStore()
	svc, nonGitProj, _ := makeTestService(t, ms, t.TempDir(), false, nil)
	probe := &stubGitProbe{
		remoteRes: RemoteProbeResult{Reachable: true, BranchExists: true, ResolvedBranch: "main"},
		wsStatus:  WorkspaceGitStatus{IsGitRepo: true, UncommittedChanges: 5, UnpushedCommits: 2},
	}
	svc.deps.GitProbe = probe
	dry, err := svc.DryRun(ctx, nonGitProj, "u1", Request{
		TargetMode: "clone-per-agent",
		GitRemote:  "https://github.com/org/repo",
		DryRun:     true,
	})
	if err != nil {
		t.Fatalf("non-git DryRun: %v", err)
	}
	if probe.inspectCalls != 0 {
		t.Fatalf("non-git project called InspectWorkspace %d time(s), want 0", probe.inspectCalls)
	}
	hasSkipWarn := false
	for _, c := range dry.Preflight {
		if c.Check == CheckWorkspaceGitInspectSkipped && c.Status == CheckStatusWarn {
			hasSkipWarn = true
		}
	}
	if !hasSkipWarn {
		t.Fatalf("non-git project missing %q warn: %+v", CheckWorkspaceGitInspectSkipped, dry.Preflight)
	}

	// (b) Git shared project with a running agent: InspectWorkspace must NOT be called, warn emitted.
	ms2 := newMemStore()
	svc2, gitProj, _ := makeTestService(t, ms2, t.TempDir(), false, nil)
	gitProj.GitRemote = "github.com/org/repo"
	gitProj.Labels[store.LabelWorkspaceMode] = store.WorkspaceModeShared
	svc2.deps.SupportedRunningRuntimes = map[string]bool{"docker": true}
	probe2 := &stubGitProbe{
		remoteRes: RemoteProbeResult{Reachable: true, BranchExists: true, ResolvedBranch: "main"},
		wsStatus:  WorkspaceGitStatus{IsGitRepo: true, UncommittedChanges: 3, UnpushedCommits: 1},
	}
	svc2.deps.GitProbe = probe2
	ag := &store.Agent{
		ID: uuid.New().String(), Slug: "active-ag", ProjectID: gitProj.ID,
		Phase: string(state.PhaseRunning), Runtime: "docker",
	}
	ms2.agents[ag.ID] = ag

	dry2, err := svc2.DryRun(ctx, gitProj, "u1", Request{TargetMode: "clone-per-agent", DryRun: true})
	if err != nil {
		t.Fatalf("running-agent DryRun: %v", err)
	}
	if probe2.inspectCalls != 0 {
		t.Fatalf("git project with running agent called InspectWorkspace %d time(s), want 0", probe2.inspectCalls)
	}
	hasSkipWarn = false
	for _, c := range dry2.Preflight {
		if c.Check == CheckWorkspaceGitInspectSkipped && c.Status == CheckStatusWarn {
			hasSkipWarn = true
		}
	}
	if !hasSkipWarn {
		t.Fatalf("git project with running agent missing %q warn: %+v", CheckWorkspaceGitInspectSkipped, dry2.Preflight)
	}

	// (c) Git shared project with a transitioning agent: InspectWorkspace must NOT be called.
	ag.Phase = string(state.PhaseStarting)
	if _, err := svc2.DryRun(ctx, gitProj, "u1", Request{TargetMode: "clone-per-agent", DryRun: true}); err != nil {
		t.Fatalf("transitioning-agent DryRun: %v", err)
	}
	if probe2.inspectCalls != 0 {
		t.Fatalf("git project with transitioning agent called InspectWorkspace %d time(s), want 0", probe2.inspectCalls)
	}

	// (d) Git shared project with only stopped agents: InspectWorkspace IS called.
	ag.Phase = string(state.PhaseStopped)
	if _, err := svc2.DryRun(ctx, gitProj, "u1", Request{TargetMode: "clone-per-agent", DryRun: true}); err != nil {
		t.Fatalf("stopped-agent DryRun: %v", err)
	}
	if probe2.inspectCalls != 1 {
		t.Fatalf("git project with stopped agent called InspectWorkspace %d time(s), want 1", probe2.inspectCalls)
	}

	// (e) Non-shared-plain (clone-per-agent) git project with a custom ResolvePaths
	// pointing at an existing directory: InspectWorkspace must NOT be called and
	// workspace_git_inspect_skipped warn is emitted.
	ms3 := newMemStore()
	nonSharedTmp := t.TempDir()
	svc3, cloneProj, _ := makeTestService(t, ms3, nonSharedTmp, false, nil)
	cloneProj.GitRemote = "github.com/org/repo"
	cloneProj.Labels[store.LabelWorkspaceMode] = store.WorkspaceModePerAgent
	customSrc := t.TempDir()
	svc3.deps.ResolvePaths = func(_ context.Context, _ *store.Project, preserveAs string) (Paths, error) {
		return Paths{
			Source:           customSrc,
			Dest:             filepath.Join(nonSharedTmp, "sd", preserveAs),
			SharedDirsParent: filepath.Join(nonSharedTmp, "sd"),
			OwnerGID:         os.Getgid(),
		}, nil
	}
	probe3 := &stubGitProbe{
		remoteRes: RemoteProbeResult{Reachable: true, BranchExists: true, ResolvedBranch: "main"},
		wsStatus:  WorkspaceGitStatus{IsGitRepo: true, UncommittedChanges: 2},
	}
	svc3.deps.GitProbe = probe3
	dry3, err := svc3.DryRun(ctx, cloneProj, "u1", Request{TargetMode: "clone-per-agent", DryRun: true})
	if err != nil {
		t.Fatalf("non-shared-plain DryRun: %v", err)
	}
	if probe3.inspectCalls != 0 {
		t.Fatalf("non-shared-plain git project called InspectWorkspace %d time(s), want 0", probe3.inspectCalls)
	}
	hasSkipWarn = false
	for _, c := range dry3.Preflight {
		if c.Check == CheckWorkspaceGitInspectSkipped && c.Status == CheckStatusWarn {
			hasSkipWarn = true
		}
	}
	if !hasSkipWarn {
		t.Fatalf("non-shared-plain git project missing %q warn: %+v", CheckWorkspaceGitInspectSkipped, dry3.Preflight)
	}

	// (f) Linked git project with a custom ResolvePaths pointing at an existing
	// directory: InspectWorkspace must NOT be called and workspace_git_inspect_skipped
	// warn is emitted.
	linkedProj := *cloneProj
	linkedProj.Labels = map[string]string{store.LabelWorkspaceMode: store.WorkspaceModeShared}
	linkedProj.ProjectType = store.ProjectTypeLinked
	dry4, err := svc3.DryRun(ctx, &linkedProj, "u1", Request{TargetMode: "clone-per-agent", DryRun: true})
	if err != nil {
		t.Fatalf("linked-project DryRun: %v", err)
	}
	if probe3.inspectCalls != 0 {
		t.Fatalf("linked git project called InspectWorkspace %d time(s), want 0", probe3.inspectCalls)
	}
	hasSkipWarn = false
	for _, c := range dry4.Preflight {
		if c.Check == CheckWorkspaceGitInspectSkipped && c.Status == CheckStatusWarn {
			hasSkipWarn = true
		}
	}
	if !hasSkipWarn {
		t.Fatalf("linked git project missing %q warn: %+v", CheckWorkspaceGitInspectSkipped, dry4.Preflight)
	}
}
