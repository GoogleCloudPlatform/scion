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

package provision

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// WorkspaceProvisionLockDirs returns, in acquisition order, every
// directory whose provisioning lock a provisioner of the shared workspace
// at workspacePath may take, derived the way ProvisionShared derives them:
//
//   - the default sentinel directory (resolveSentinelDir of an input with
//     no SentinelDir: the workspace's parent, the project root), which the
//     hub-side Cloud Run provisioner locks;
//   - the project state directory (ProjectStateDir), which the Kubernetes
//     provisioning init container and the broker lock.
//
// No provisioner takes both, so taking them in this fixed order cannot
// form a cycle with any of them.
func WorkspaceProvisionLockDirs(workspacePath string) []string {
	in := ProvisionInput{Resolved: ResolvedWorkspace{HostPath: workspacePath}}
	return []string{resolveSentinelDir(in), ProjectStateDir(workspacePath)}
}

// WithWorkspaceProvisionLocks runs fn while holding every provisioning lock
// a provisioner of the shared workspace at workspacePath may take
// (WorkspaceProvisionLockDirs), so one-shot work that places the
// workspace's content (the project storage migration, ptone/scion#5819)
// excludes a concurrent first provisioning on every runtime for its whole
// duration. The locks are the ones ProvisionShared takes (heartbeat, stale
// reclaim); fn runs under their combined context, which is cancelled when
// any of them is lost.
//
// Every lock directory must already exist: the caller creates the state
// directory with the broker's leaf contract (shareddirs.EnsureLeaf),
// because a directory created here would lack the setgid bit and default
// ACL the provisioning init container needs.
func WithWorkspaceProvisionLocks(ctx context.Context, workspacePath string, fn func(ctx context.Context) error) (runErr error) {
	if workspacePath == "" || !filepath.IsAbs(workspacePath) {
		return errors.New("provision: an absolute workspace path is required")
	}
	dirs := WorkspaceProvisionLockDirs(workspacePath)
	for _, dir := range dirs {
		fi, err := os.Lstat(dir)
		if err != nil {
			return fmt.Errorf("provision: provisioning lock directory: %w", err)
		}
		if !fi.IsDir() {
			return fmt.Errorf("provision: provisioning lock directory %s is not a directory", dir)
		}
	}
	held, err := acquireOrderedFileLocks(ctx, dirs, defaultFileLockWait())
	if err != nil {
		return fmt.Errorf("provision: acquire provisioning locks: %w", err)
	}
	// Deferred so a panic in fn still releases the locks.
	defer func() {
		if relErr := held.release(); relErr != nil && runErr == nil {
			runErr = fmt.Errorf("provision: release provisioning locks: %w", relErr)
		}
	}()
	return fn(held.ctx)
}

// WithSharerLock runs fn while holding the provisioning lock(s) that serialize
// shared-worktree registration and teardown for repoRoot (ptone/scion#5591).
//
// When sharedBase is true (a worktree-per-agent shared base at
// <projectRoot>/workspace), it acquires the lock in every existing directory
// from WorkspaceProvisionLockDirs(repoRoot), in the same fixed order as
// WithWorkspaceProvisionLocks (project root, then ProjectStateDir), so it
// excludes any concurrent ProvisionShared regardless of which sentinel
// directory that provisioner locks and cannot deadlock with it or with
// WithWorkspaceProvisionLocks.
//
// When sharedBase is false (a local or linked git checkout whose worktrees are
// provisioned by ProvisionAgent), it acquires the file lock inside
// <repoRoot>/.git/scion-sharers. If createDir is false and that directory does
// not exist yet (no sharers have been registered for this repository), fn runs
// without creating the directory.
func WithSharerLock(ctx context.Context, repoRoot string, sharedBase, createDir bool, fn func(ctx context.Context) error) (runErr error) {
	if repoRoot == "" || !filepath.IsAbs(repoRoot) {
		return errors.New("provision: an absolute repository root is required")
	}
	var dirs []string
	if sharedBase {
		for _, dir := range WorkspaceProvisionLockDirs(repoRoot) {
			fi, err := os.Lstat(dir)
			if err != nil {
				if os.IsNotExist(err) {
					continue
				}
				return fmt.Errorf("provision: sharer lock directory: %w", err)
			}
			if !fi.IsDir() {
				return fmt.Errorf("provision: sharer lock directory %s is not a directory", dir)
			}
			dirs = append(dirs, dir)
		}
		if len(dirs) == 0 {
			return fmt.Errorf("provision: no existing provisioning lock directory for %s", repoRoot)
		}
	} else {
		dir := filepath.Join(repoRoot, ".git", sharerDir)
		fi, err := os.Lstat(dir)
		if err != nil {
			if os.IsNotExist(err) {
				if !createDir {
					return fn(ctx)
				}
				// Only create .git/scion-sharers when .git itself is an
				// existing directory (never turn a non-git path into one).
				gitFi, gitErr := os.Stat(filepath.Join(repoRoot, ".git"))
				if gitErr != nil || !gitFi.IsDir() {
					return fn(ctx)
				}
				dirs = []string{dir}
			} else {
				return fmt.Errorf("provision: sharer lock directory: %w", err)
			}
		} else {
			if !fi.IsDir() {
				return fmt.Errorf("provision: sharer lock directory %s is not a directory", dir)
			}
			dirs = []string{dir}
		}
	}
	held, err := acquireOrderedFileLocks(ctx, dirs, defaultFileLockWait())
	if err != nil {
		return fmt.Errorf("provision: acquire sharer lock: %w", err)
	}
	defer func() {
		if relErr := held.release(); relErr != nil && runErr == nil {
			runErr = fmt.Errorf("provision: release sharer lock: %w", relErr)
		}
	}()
	return fn(held.ctx)
}
