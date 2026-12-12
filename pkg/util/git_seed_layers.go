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

package util

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// RuntimeBindsPrivateGitConfig reports whether the named container runtime
// binds the agent's private copy of .git/config over the repository's (docker,
// podman, docker-sandbox). Only there can keys that name a command or a hook
// location be left out of what the agent's git reads; the Apple container
// runtime reads the repository config directly, so there they are refused.
func RuntimeBindsPrivateGitConfig(runtimeName string) bool {
	return runtimeName == "docker" || runtimeName == "podman" || runtimeName == "docker-sandbox"
}

// CheckAgentStartGitConfig runs the exact read-only repository git config
// checks that agent start runs before seeding an agent's private copy of
// .git/config:
//   - verifies <repoRoot>/.git is a real directory;
//   - resolves the broker-trusted worktree admin directory name for workspace
//     (TrustedWorktreeAdminName) and refuses if workspace has an untrusted or
//     unresolvable .git entry;
//   - checks .git/config, <commonDir>/config.worktree, and (for linked
//     worktrees) <commonDir>/worktrees/<adminName>/config.worktree against the
//     seed rules (CheckSeedRepoConfigLayers), including the git cross-check;
//   - checks reachable submodule admin dirs and gitlinks (CheckSeedSubmodules).
//
// stripNeverCarry selects whether keys that name a command or hook location are
// left out of .git/config (docker, podman) or refused there too (Apple
// container runtime). It writes nothing to disk.
func CheckAgentStartGitConfig(ctx context.Context, repoRoot, workspace string, stripNeverCarry bool) error {
	gitDir := filepath.Join(repoRoot, ".git")
	// The repository's .git must be a real directory: every path the checks
	// below derive from it then matches the one git walks.
	if fi, err := os.Lstat(gitDir); err != nil || !fi.IsDir() {
		return fmt.Errorf("the repository's .git must be a real directory, not a symlink or gitfile (%s)", gitDir)
	}
	adminName, ok := TrustedWorktreeAdminName(gitDir, workspace)
	if !ok && workspace != "" {
		// Without a resolved admin name, the workspace's .git may only be absent
		// (no own worktree layer) or a real directory (the main checkout).
		fi, err := os.Lstat(filepath.Join(workspace, ".git"))
		if (err != nil && !errors.Is(err, fs.ErrNotExist)) || (err == nil && !fi.IsDir()) {
			return fmt.Errorf("cannot resolve the broker-recorded worktree admin directory for workspace %q against %q; refusing to seed the repository config", workspace, gitDir)
		}
	}
	if err := CheckSeedRepoConfigLayers(ctx, gitDir, adminName, stripNeverCarry); err != nil {
		return err
	}
	// Only after the layers pass: the submodule check runs git against them.
	wt := workspace
	if wt == "" {
		wt = repoRoot
	}
	return CheckSeedSubmodules(ctx, gitDir, wt, adminName)
}

// maxSeedConfigLayerSize caps how much of one repository config file the seed
// check reads.
const maxSeedConfigLayerSize = 1 << 20 // 1 MiB

// Fixed labels for the config layers an agent's git reads raw (bound read-only
// from the host, never rewritten). They name the layer in a refusal and are
// never built from a path.
const (
	seedLayerCommonWorktree = "config.worktree"
	seedLayerOwnWorktree    = "the worktree's config.worktree"
	// seedLayerCombined labels a cross-check over .git/config and the
	// config.worktree layers above, where the differing key may come from any
	// of them.
	seedLayerCombined = ".git/config or a config.worktree"
)

// CheckSeedRepoConfigLayers checks, before an agent is seeded, the repository
// config files the agent's git reads besides its seeded copy of .git/config:
// <commonDir>/config.worktree and, when adminName is set (the broker-trusted
// name from TrustedWorktreeAdminName), <commonDir>/worktrees/<adminName>/
// config.worktree. These layers are bound raw, so nothing is redacted from
// them: every key in them is checked with the seed rules (seedUnpinnedRefuse
// applies) and NO exemption, so a key the redactor would drop refuses too. They
// are checked whether or not extensions.worktreeConfig is set; an absent file
// is empty.
//
// <commonDir>/config is checked again here with the seed rules and the
// isDroppedKey exemption, exactly as PrepareSeededGitConfig checks it, so no
// include directive in it is followed by the git call below. With
// stripNeverCarry (the runtime binds the agent's private copy of .git/config),
// a key that names a command or a hook location is not refused in
// <commonDir>/config: the copy leaves it out. It is still refused in both
// config.worktree layers, which are bound raw. Such a key in the real file
// runs nothing here: the only git calls the seed makes are config --list and
// ls-files --stage, with no work tree, output read through a pipe (never a
// TTY), and no remote. The HostGitArgs pins also turn off hooksPath, fsmonitor
// and pager; the other keys (editors, aliases, filters, diff drivers, ssh and
// proxy commands) are inert only because those two commands never reach them. Then the parsed
// entries of all files are cross-checked against git's own listing
// (crossCheckAgainstGit), run with GIT_DIR and GIT_COMMON_DIR set explicitly so
// git never resolves a work-tree gitfile, and with no global or system config.
//
// Every layer is checked before any refusal is returned, so one error names
// every refused key in every layer: a *RepoConfigRefusedError (Layer names the
// file) for one, a *RepoConfigRefusals for more. The cross-check runs only
// when no key is refused, because git must not run on a refused config; a
// cross-check refusal therefore comes alone. Anything it cannot read or parse
// is an error (fail closed).
func CheckSeedRepoConfigLayers(ctx context.Context, commonDir, adminName string, stripNeverCarry bool) error {
	return checkSeedRepoConfigLayers(ctx, commonDir, adminName, stripNeverCarry, readSeedConfigLayer)
}

// checkSeedRepoConfigLayers is CheckSeedRepoConfigLayers with the layer reader
// passed in, so a test can make the parsed set differ from what git reads and
// see the cross-check refuse.
func checkSeedRepoConfigLayers(ctx context.Context, commonDir, adminName string, stripNeverCarry bool, read func(path, label string) ([]gitConfigVar, error)) error {
	if err := refuseRootCommonDirRedirect(filepath.Dir(commonDir), true, AudienceRemote); err != nil {
		return err
	}
	type layer struct {
		path   string
		label  string
		exempt func(gitConfigVar) bool
		strip  bool
	}
	layers := []layer{
		{filepath.Join(commonDir, "config"), "", isDroppedKey, stripNeverCarry},
		{filepath.Join(commonDir, "config.worktree"), seedLayerCommonWorktree, nil, false},
	}
	gitDir := commonDir
	if adminName != "" {
		gitDir = filepath.Join(commonDir, "worktrees", adminName)
		layers = append(layers, layer{filepath.Join(gitDir, "config.worktree"), seedLayerOwnWorktree, nil, false})
	}
	var parsed []gitConfigVar
	var refusals []*RepoConfigRefusedError
	for _, l := range layers {
		vars, err := read(l.path, l.label)
		if err != nil {
			return err
		}
		r, _ := collectSeedRefusals(l.label, vars, RepoPolicyLinked, l.exempt, l.strip)
		refusals = append(refusals, r...)
		parsed = append(parsed, vars...)
	}
	// git must not run on a config with a refused key (an include among them),
	// so the cross-check runs only when every layer passes.
	if err := joinSeedRefusals(refusals, true); err != nil {
		return err
	}
	return crossCheckAgainstGit(ctx, commonDir, seedGitEnv(gitDir, commonDir), parsed, seedLayerCombined, true, AudienceRemote)
}

// readSeedConfigLayer reads one config file as data (no symlink followed, no
// FIFO blocked) and parses it. An absent file is empty. label names the layer
// in errors ("" is the repository's .git/config).
func readSeedConfigLayer(path, label string) ([]gitConfigVar, error) {
	name := label
	if name == "" {
		name = ".git/config"
	}
	data, err := readSmallRegularFile(path, maxSeedConfigLayerSize)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("cannot read the repository's %s to check it (refusing): %w", name, err)
	}
	vars, err := parseGitConfigFile(data)
	if err != nil {
		return nil, fmt.Errorf("cannot parse the repository's %s (refusing): %w", name, err)
	}
	return vars, nil
}
