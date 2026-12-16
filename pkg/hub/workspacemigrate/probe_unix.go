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
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/gitref"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

const maxProbeStderrBytes = 8192

// RunLsRemote executes `git ls-remote --symref -- <remoteURL> HEAD refs/heads/<branch>`
// through util.RunHostGit and util.HostGitRemote in an empty temporary directory
// so no local repository config or host credentials are ever consulted (§2).
func RunLsRemote(ctx context.Context, remote *util.HostGitRemote, remoteURL, branch string, extraConfig, extraEnv []string) (RemoteProbeResult, error) {
	if remote == nil {
		return RemoteProbeResult{}, fmt.Errorf("ls-remote probe requires a HostGitRemote")
	}
	tmpDir, err := os.MkdirTemp("", "scion-wm-probe-*")
	if err != nil {
		return RemoteProbeResult{}, fmt.Errorf("create ls-remote temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	queryBranch := strings.TrimSpace(branch)
	refArg := "refs/heads/" + queryBranch
	if queryBranch == "" {
		// Also query DefaultBranch so detached-HEAD or dumb-HTTP remotes that
		// omit the HEAD symref can still verify the fallback branch in one call.
		refArg = "refs/heads/" + DefaultBranch
	}

	opts := util.HostGitOptions{
		Config:   extraConfig,
		Env:      extraEnv,
		Network:  true,
		Remote:   remote,
		Ceiling:  util.CeilingOn,
		Audience: util.AudienceRemote,
	}
	res := util.RunHostGit(ctx, tmpDir, opts, "ls-remote", "--symref", "--", remoteURL, "HEAD", refArg)
	if res.Err != nil || res.ExitCode != 0 {
		return RemoteProbeResult{
			Reachable: false,
			Detail:    sanitizeLsRemoteError(res.Stderr, res.Err),
			RawStderr: boundStderr(res.Stderr, maxProbeStderrBytes),
		}, nil
	}

	return ParseLsRemoteOutput(string(res.Stdout), queryBranch), nil
}

// ParseLsRemoteOutput parses the stdout of `git ls-remote --symref <url> HEAD refs/heads/<branch>`
// and resolves the target branch and whether it exists on the remote.
func ParseLsRemoteOutput(stdout, requestedBranch string) RemoteProbeResult {
	var headSymrefBranch string
	headHasCommit := false
	branches := make(map[string]bool)

	for _, rawLine := range strings.Split(stdout, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "ref:") {
			// Format: "ref: refs/heads/<branch>\tHEAD"
			fields := strings.Fields(strings.TrimPrefix(line, "ref:"))
			if len(fields) >= 2 && fields[1] == "HEAD" {
				if target, ok := strings.CutPrefix(fields[0], "refs/heads/"); ok && target != "" && gitref.ValidBranch(target) == nil {
					headSymrefBranch = target
				}
			}
			continue
		}
		// Format: "<oid>\t<refname>"
		parts := strings.SplitN(line, "\t", 2)
		if len(parts) != 2 {
			continue
		}
		oid := strings.TrimSpace(parts[0])
		ref := strings.TrimSpace(parts[1])
		if oid == "" {
			continue
		}
		if ref == "HEAD" {
			headHasCommit = true
		} else if b, ok := strings.CutPrefix(ref, "refs/heads/"); ok && b != "" {
			branches[b] = true
		}
	}

	if requestedBranch != "" {
		return RemoteProbeResult{
			Reachable:      true,
			ResolvedBranch: requestedBranch,
			BranchExists:   branches[requestedBranch],
		}
	}

	if headSymrefBranch != "" {
		return RemoteProbeResult{
			Reachable:      true,
			ResolvedBranch: headSymrefBranch,
			BranchExists:   headHasCommit || branches[headSymrefBranch],
		}
	}

	return RemoteProbeResult{
		Reachable:      true,
		ResolvedBranch: DefaultBranch,
		BranchExists:   branches[DefaultBranch],
	}
}

// workspaceInspectHostGitOptions constructs the read-only util.HostGitOptions
// used by InspectWorkspaceGit after workspaceDir/.git has been verified to be a
// real directory inside resolvedWS. Setting safe.directory prevents cross-UID
// shared-storage workspaces from failing with dubious ownership.
func workspaceInspectHostGitOptions(resolvedWS string) util.HostGitOptions {
	env := append(util.HostGitEnv(os.Environ()), "GIT_OPTIONAL_LOCKS=0")
	return util.HostGitOptions{
		Config:        []string{"safe.directory=" + resolvedWS},
		Env:           env,
		SkipLFSSmudge: true,
		Audience:      util.AudienceRemote,
	}
}

// InspectWorkspaceGit runs read-only `git status --porcelain` and
// `git rev-list --count @{u}..` (falling back to `HEAD --not --remotes` when no
// upstream tracking branch is configured) on workspaceDir via util.RunHostGit.
//
// `.git` must be a real directory (not a symlink and not a `gitdir:` file)
// resolving inside workspaceDir; otherwise inspection is skipped with a
// path-free reason without invoking git.
func InspectWorkspaceGit(ctx context.Context, workspaceDir string) (WorkspaceGitStatus, error) {
	resolvedWS, err := filepath.EvalSymlinks(workspaceDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return WorkspaceGitStatus{IsGitRepo: false}, nil
		}
		return WorkspaceGitStatus{
			IsGitRepo:            true,
			InspectSkippedReason: "unable to resolve workspace directory",
		}, nil
	}

	gitPath := filepath.Join(resolvedWS, ".git")
	fi, err := os.Lstat(gitPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return WorkspaceGitStatus{IsGitRepo: false}, nil
		}
		return WorkspaceGitStatus{
			IsGitRepo:            true,
			InspectSkippedReason: "unable to inspect .git entry",
		}, nil
	}
	if !fi.IsDir() {
		return WorkspaceGitStatus{
			IsGitRepo:            true,
			InspectSkippedReason: ".git is not a real directory",
		}, nil
	}
	resolvedGit, err := filepath.EvalSymlinks(gitPath)
	if err != nil || resolvedGit != gitPath {
		return WorkspaceGitStatus{
			IsGitRepo:            true,
			InspectSkippedReason: ".git does not resolve inside workspace",
		}, nil
	}

	status := WorkspaceGitStatus{IsGitRepo: true}
	opts := workspaceInspectHostGitOptions(resolvedWS)

	// 1. Uncommitted / untracked files.
	stRes := util.RunHostGit(ctx, resolvedWS, opts, "status", "--porcelain")
	if stRes.Err != nil || stRes.ExitCode != 0 {
		status.InspectSkippedReason = sanitizeGitError("git status", stRes.Stderr, stRes.Err)
		return status, nil
	}
	for _, line := range strings.Split(string(stRes.Stdout), "\n") {
		if strings.TrimSpace(line) != "" {
			status.UncommittedChanges++
		}
	}

	// 2. Unpushed commits ahead of upstream tracking branch.
	revRes := util.RunHostGit(ctx, resolvedWS, opts, "rev-list", "--count", "@{u}..")
	if revRes.Err != nil {
		status.InspectSkippedReason = sanitizeGitError("git rev-list", revRes.Stderr, revRes.Err)
		return status, nil
	}
	if revRes.ExitCode == 0 {
		if n, err := strconv.Atoi(strings.TrimSpace(string(revRes.Stdout))); err == nil && n > 0 {
			status.UnpushedCommits = n
		}
		return status, nil
	}

	// Fallback when no upstream tracking branch is configured: count commits on
	// HEAD not reachable from any remote-tracking ref.
	fbRes := util.RunHostGit(ctx, resolvedWS, opts, "rev-list", "--count", "HEAD", "--not", "--remotes")
	if fbRes.Err != nil {
		status.InspectSkippedReason = sanitizeGitError("git rev-list", fbRes.Stderr, fbRes.Err)
		return status, nil
	}
	if fbRes.ExitCode == 0 {
		if n, err := strconv.Atoi(strings.TrimSpace(string(fbRes.Stdout))); err == nil && n > 0 {
			status.UnpushedCommits = n
		}
	}

	return status, nil
}

// sanitizeGitError returns a bounded, host-path-free summary for workspace git
// inspection failures so no server filesystem paths leak into PreflightCheck.Detail.
func sanitizeGitError(op string, _ []byte, runErr error) string {
	if runErr != nil {
		if errors.Is(runErr, context.DeadlineExceeded) {
			return op + " timed out"
		}
		if errors.Is(runErr, context.Canceled) {
			return op + " canceled"
		}
		var refused *util.RepoConfigRefusedError
		if errors.As(runErr, &refused) {
			msg := strings.TrimSpace(refused.Error())
			if !strings.Contains(msg, "/") && !strings.Contains(msg, `\`) {
				if len(msg) > 240 {
					msg = msg[:240] + "..."
				}
				return msg
			}
			return "repository git config refused by host policy"
		}
		if errors.Is(runErr, util.ErrRepoConfigChanged) {
			return "repository git config changed during inspection"
		}
	}
	return op + " refused or failed"
}

func boundStderr(stderr []byte, maxBytes int) string {
	if len(stderr) <= maxBytes {
		return string(stderr)
	}
	return string(stderr[:maxBytes])
}

// sanitizeLsRemoteError maps git ls-remote failures to fixed, path- and
// URL-free category strings so raw git or libcurl stderr never leaks into API
// responses. Full bounded stderr is retained separately in RawStderr for
// internal classification.
func sanitizeLsRemoteError(stderr []byte, runErr error) string {
	lower := strings.ToLower(string(stderr))

	for _, needle := range []string{
		"authentication failed",
		"access denied",
		"could not read username",
		"terminal prompts disabled",
		"returned error: 401",
		"returned error: 403",
		"permission denied",
	} {
		if strings.Contains(lower, needle) {
			return "authentication failed"
		}
	}

	if strings.Contains(lower, "repository not found") || strings.Contains(lower, "returned error: 404") {
		return "repository or branch not found"
	}

	if errors.Is(runErr, context.DeadlineExceeded) {
		return "remote unreachable"
	}
	for _, needle := range []string{
		"could not resolve host",
		"failed to connect",
		"connection refused",
		"connection timed out",
		"operation timed out",
		"network is unreachable",
		"no route to host",
		"connection reset",
		"ssl certificate",
		"certificate verification",
		"tls",
		"unable to access",
		"returned error: 5",
	} {
		if strings.Contains(lower, needle) {
			return "remote unreachable"
		}
	}

	return "ls-remote failed"
}
