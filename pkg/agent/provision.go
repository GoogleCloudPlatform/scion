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

package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/agenthome"
	"github.com/GoogleCloudPlatform/scion/pkg/agentinfolock"
	"github.com/GoogleCloudPlatform/scion/pkg/agentplugin"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/provision"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/GoogleCloudPlatform/scion/resources"
	"github.com/google/uuid"
)

// ErrAgentProjectUnresolved is returned by DeleteAgentFiles,
// DeleteAgentFilesForHubProject and DeleteHubAgentFiles when the project
// path resolves to no existing project directory.
var ErrAgentProjectUnresolved = errors.New("the agent's project directory does not exist")

// DeleteAgentFiles removes agentName's files in the project projectPath
// resolves to (its agent directory and workspace, worktree and, with
// removeBranch, branch, and its external per-agent state). It never touches
// another project's directories; the global project's agents are deleted
// only when the global project is the target. It is DeleteHubAgentFiles
// with no sharer key (the agent name, as a local-mode agent is registered)
// and no Hub project ID.
//
// It resolves the external per-agent state from the project-id marker only.
// A caller that knows the Hub project ID the agent was started with uses
// DeleteAgentFilesForHubProject (or DeleteHubAgentFiles), so delete resolves
// the agent's state directory with the same Hub project ID lookup uses.
func DeleteAgentFiles(agentName string, projectPath string, removeBranch bool) (bool, error) {
	return deleteAgentFiles(agentName, "", projectPath, "", removeBranch, false, false)
}

// DeleteAgentFilesForHubProject is DeleteAgentFiles for an agent started
// with the Hub project ID hubProjectID. Besides everything DeleteAgentFiles
// removes, it removes the agent's state directory as GetAgent and
// ProvisionAgent resolve it from that ID (config.AgentDirForProject with
// the shared-workspace root), when that is a different directory from the
// ones DeleteAgentFiles already removes. An empty hubProjectID is exactly
// DeleteAgentFiles.
func DeleteAgentFilesForHubProject(agentName, projectPath, hubProjectID string, removeBranch bool) (bool, error) {
	return deleteAgentFiles(agentName, "", projectPath, hubProjectID, removeBranch, false, false)
}

// Seams for tests that force a failure of the last sharer's worktree
// teardown and of the directory removals in deleteAgentFiles. Every
// removal result is handled.
var (
	removeWorktree            = util.RemoveWorktree
	removeWorktreeForced      = util.RemoveWorktreeForced
	removeWorktreeEntry       = util.RemoveWorktreeEntryIn
	removeWorktreeEntryForced = util.RemoveWorktreeEntryForcedIn
	deleteBranchByName        = util.DeleteBranchIn
)

// DeleteHubAgentFiles is DeleteAgentFiles for a hub agent: sharerKey is the
// key the agent is registered under in a worktree-per-agent shared base
// (the sharer registry entry and the worktree directory
// <base>/worktrees/<key>), and hubProjectID is the Hub project ID it was
// started with. A Runtime Broker provisions a hub agent under its hub agent
// ID, so its delete and failed-start cleanups pass that ID; an empty
// sharerKey means agentName, as for local mode. When nothing is registered
// under sharerKey, agentName is looked up as well, since an agent
// provisioned through ProvisionAgent (local mode, a workstation's linked
// checkout) is registered by name. Everything else (the agent and external
// directories, the branch fallback) is keyed on agentName. With a
// non-empty hubProjectID it also removes the agent's state directory as
// DeleteAgentFilesForHubProject does; an empty one changes nothing.
//
// For the last sharer of a worktree the worktree is removed first, then
// git's entry for it, and only then the registry entry, so a failure in
// either removal leaves the registry entry in place and a retry finds the
// same state.
func DeleteHubAgentFiles(agentName, sharerKey, projectPath, hubProjectID string, removeBranch bool) (bool, error) {
	return deleteAgentFiles(agentName, sharerKey, projectPath, hubProjectID, removeBranch, false, false)
}

// DeleteHubAgentFilesForced is DeleteHubAgentFiles for a forced delete
// (ptone/scion#5597): for the last sharer of a shared worktree, it uses
// forced worktree-entry removal ("git worktree remove -f -f") after all
// containment, guard, and sharer-refcount checks pass, so a locked worktree
// entry can be cleared and its sharer registry entry removed. Other sharers
// and containment checks are unaffected.
func DeleteHubAgentFilesForced(agentName, sharerKey, projectPath, hubProjectID string, removeBranch bool) (bool, error) {
	return deleteAgentFiles(agentName, sharerKey, projectPath, hubProjectID, removeBranch, false, true)
}

// DeleteStartFailureFiles is DeleteHubAgentFiles for the cleanup after a
// failed start: it removes only what that start's provisioning added.
//   - No branch is deleted, by the worktree removal or by name: the start
//     may have checked out a branch that already existed, with commits of
//     its own.
//   - For the last sharer, the worktree is removed only when the registry
//     records it at the key's own path for the project's layout
//     (startFailureOwnWorktreePaths), the only place provisioning creates
//     a worktree for that key in that layout. A worktree the start joined
//     (named by the registry or found in git's worktree list) is left in
//     place, and the key is only unregistered from it.
//
// Two consequences are accepted:
//   - a branch the failed start created is left behind (it holds no
//     commits of its own);
//   - a worktree at the agent's own path that an earlier agent with the
//     same identity left behind is removed like one this start created,
//     its branch kept. The identity is the start's key or, when only the
//     agent name is registered, the name: the own path is then
//     <sharedBase>/worktrees/<name> or agents/<name>/workspace. The same
//     holds for an unregistered worktree at either of those paths, which
//     the removals after the registry lookup reach. The run-owner checks
//     before this cleanup skip files of another run.
func DeleteStartFailureFiles(agentName, sharerKey, projectPath, hubProjectID string) error {
	_, err := deleteAgentFiles(agentName, sharerKey, projectPath, hubProjectID, false, true, false)
	return err
}

// startFailureOwnWorktreePaths returns the paths where provisioning creates
// the worktree of the agent registered under key:
//   - <sharedBase>/worktrees/<key> (provision.WorktreePath), only when the
//     project has a worktree-per-agent shared base (ProvisionShared);
//   - <projectDir>/agents/<name>/workspace, only for an agent registered
//     by its name (ProvisionAgent: a linked checkout or local mode).
//
// A linked checkout has no shared base, so a worktree elsewhere in it,
// under its own worktrees directory for example, is never one of these.
// The result is never nil; it is empty when no path applies.
func startFailureOwnWorktreePaths(layout agentProjectLayout, projectDir, key, agentName string) []string {
	own := []string{}
	if layout.sharedBaseIsRepo {
		own = append(own, provision.WorktreePath(layout.sharedBase, key))
	}
	if key == agentName && projectDir != "" {
		own = append(own, filepath.Join(projectDir, "agents", agentName, "workspace"))
	}
	return own
}

// isOwnWorktreePath reports whether wtPath is one of own, compared as
// written (cleaned), and resolves: a path that does not resolve (missing,
// or a resolution error) is never reported as own, so the caller leaves
// it in place.
func isOwnWorktreePath(wtPath string, own []string) bool {
	for _, o := range own {
		if filepath.Clean(wtPath) != filepath.Clean(o) {
			continue
		}
		_, err := filepath.EvalSymlinks(wtPath)
		return err == nil
	}
	return false
}

// deleteAgentFiles implements DeleteHubAgentFiles, DeleteHubAgentFilesForced,
// and, with startFailure, DeleteStartFailureFiles (which passes removeBranch false).
func deleteAgentFiles(agentName, sharerKey, projectPath, hubProjectID string, removeBranch, startFailure, force bool) (bool, error) {
	// Every path built below joins agentName onto some directory -- the
	// project's agents dir, the external per-agent
	// state dir, or the shared worktree base -- so an unvalidated name could
	// otherwise resolve outside all of them (e.g. "../sibling"). Containment
	// under checkAgentDirContained is invariant of which root and
	// sharedWorkspace value is passed: a name it accepts is a direct,
	// single-element child of every root; a name it rejects escapes every
	// root the same way. Validating once here, before any of the joins or
	// filesystem operations below, is therefore sufficient to guard every
	// branch regardless of which directory ends up being touched.
	if _, err := checkAgentDirContained(projectPath, agentName, false); err != nil {
		return false, fmt.Errorf("delete: %w", err)
	}
	sharerKey, err := validateSharerKey(projectPath, agentName, sharerKey)
	if err != nil {
		return false, fmt.Errorf("delete: %w", err)
	}

	// The agent's files live under its project only. A project path that
	// resolves to no existing project directory has nothing of the agent's
	// to delete: it is reported (ErrAgentProjectUnresolved), never resolved
	// to another project.
	if pd, err := config.GetResolvedProjectDir(projectPath); err != nil {
		return false, fmt.Errorf("delete: %w: %v", ErrAgentProjectUnresolved, err)
	} else if _, statErr := os.Stat(pd); errors.Is(statErr, fs.ErrNotExist) {
		return false, fmt.Errorf("delete: %w: %s", ErrAgentProjectUnresolved, pd)
	}

	var agentsDirs []string
	branchDeleted := false
	var repoRoot string
	var externalAgentDir string
	var hubAgentDir string // state dir resolved from hubProjectID, when distinct
	// legacyAgentDir is the retired in-project state dir an agent of a
	// shared project configuration had before the configuration moved to
	// the project root (config.LegacySharedProjectAgentDir); removed with
	// the agent (ptone/scion#5835). Its state in the broker-local external
	// root is externalAgentDir (layout.externalAgentsRoot).
	var legacyAgentDir string
	var worktreeDir string // worktree-per-agent: agent's worktree path
	// ownWorktreePaths lists the paths where this agent's own worktree may
	// be registered. Only these entries are removed from git's worktree
	// list; other worktrees' entries are never touched (ptone/scion#5060).
	var ownWorktreePaths []string
	// sharedBaseWorktrees are the agent's paths under the worktree-per-agent
	// shared base (for its sharer key and, when different, its name). They
	// are added to ownWorktreePaths only once the sharer check below has
	// shown that no other agent still uses them.
	var sharedBaseWorktrees []string
	var globalWorkspaceDir string
	// resolvedProjectDir is config.GetResolvedProjectDir's return value,
	// captured here (rather than only inside the block below) so the
	// sharer-registry calls further down can pass it through as the
	// ProvisionAgent-layout shape check's root — see
	// provision.WorktreePathIsScionCreated's doc comment on why this must be
	// the actual resolved project directory, not derived from repoRoot.
	var resolvedProjectDir string
	// layout is resolved once and shared with the guard.
	var layout agentProjectLayout
	if projectDir, err := config.GetResolvedProjectDir(projectPath); err == nil {
		resolvedProjectDir = projectDir
		// A shared project configuration's in-project agents root is on
		// the share, in the hub-owned configuration: never a delete target.
		if !config.IsSharedProjectConfigDir(projectDir) {
			agentsDirs = append(agentsDirs, filepath.Join(projectDir, "agents"))
		}
		if legacy := config.LegacySharedProjectAgentDir(projectDir, agentName); legacy != "" {
			legacyAgentDir = legacy
			agentsDirs = append(agentsDirs, filepath.Dir(legacy))
		}

		// The global project's own per-agent workspace
		// (~/.scion/workspace/<agentName>, see ProvisionAgent's Case 3) is
		// not under either agentsDir above, so it needs its own cleanup
		// target: unlike every other project type, where agentDir's own
		// "workspace" subdirectory is already in dirsToDelete below, a
		// global-project agent's actual workspace lives outside agentDir
		// entirely, and removing only agentDir would orphan it.
		if config.IsGlobalProjectDir(projectDir) {
			globalWorkspaceDir = filepath.Join(projectDir, "workspace", agentName)
		}

		// Determine repo root for worktree pruning and branch cleanup
		// (resolveAgentProjectLayout). For worktree-per-agent the shared
		// base lives at <projectRoot>/workspace; otherwise the repository
		// is resolved from projectDir itself, which MUST match the base
		// used at sharer registration (ProvisionAgent), or the refcount
		// lookup (FindBranchForAgent/UnregisterSharer) would miss.
		layout = resolveAgentProjectLayout(projectDir)
		repoRoot = layout.repoRoot
		if layout.sharedBaseIsRepo {
			// The agent's worktree is at worktrees/<sharerKey>; an agent
			// registered by name has it at worktrees/<agentName>.
			for _, key := range sharerKeys(sharerKey, agentName) {
				wtPath := filepath.Join(layout.sharedBase, "worktrees", key)
				sharedBaseWorktrees = append(sharedBaseWorktrees, wtPath)
				if worktreeDir == "" {
					if _, statErr := os.Stat(wtPath); statErr == nil {
						worktreeDir = wtPath
					}
				}
			}
		}

		// Check for external agent home (git project split storage)
		if layout.externalAgentsRoot != "" {
			externalAgentDir = filepath.Join(layout.externalAgentsRoot, agentName)
		}

		hubAgentDir = hubStateDirToRemove(projectDir, agentName, hubProjectID, externalAgentDir)
	}

	// Every removal below passes the guard (projectAgentFilesGuard): only
	// the agent's own directories may be removed, never a project
	// workspace. Each removal acts on the path the guard returns.
	// A sharer key other than the name owns its worktree under the shared
	// base too, so that path is one of the agent's own. hubAgentDir (when
	// set) is one of the agent's own directories, the state dir
	// ProvisionAgent's guard also trusts, and so is legacyAgentDir (when
	// set); each is verified like an extra root (anchored at its parent, not
	// trusted when it resolves elsewhere). An empty extra root is ignored.
	keyRoots := []string{hubAgentDir, legacyAgentDir}
	if sharerKey != agentName && layout.sharedBaseIsRepo {
		keyRoots = append(keyRoots, filepath.Join(layout.sharedBase, "worktrees", sharerKey))
	}
	guard := projectAgentFilesGuardWithLayout(context.Background(), resolvedProjectDir, layout, agentName, keyRoots...)
	// Empty-per-agent (design #2703): the agent's workspace is a private,
	// non-git directory that owns no worktree or branch. Even when the
	// agent ran `git init` in it, or the project sits inside an enclosing
	// repository with a same-named branch, delete must only remove the
	// agent's directories -- never a worktree, a sharer registration, a
	// prune of the enclosing repo, or a branch.
	emptyPerAgent := persistedEmptyPerAgent(agentsDirs, externalAgentDir, agentName)
	if emptyPerAgent {
		util.Debugf("delete: %s is empty-per-agent; skipping worktree and branch cleanup", agentName)
		repoRoot = ""
		worktreeDir = ""
	}

	// Phase 1: synchronous git operations (worktree removal, pruning, branch cleanup).
	// No background deletions happen here to avoid triggering macOS autofs
	// in a goroutine that could block git subprocess I/O system-wide.
	var dirsToDelete []string

	// --- Refcount path: shared-worktree teardown (#168 I3, #5591) ---
	//
	// Before the legacy worktree-removal blocks, check the sharer registry.
	// If this agent is registered as a sharer, unregister it and decide
	// whether to remove the shared worktree based on remaining sharers.
	//
	// Hold the provisioning/sharer lock across the registry lookup and
	// teardownSharer (including the last-sharer worktree removal and
	// unregister) so a concurrent ProvisionShared or ProvisionAgent join
	// cannot register between ListSharers and worktree removal: either the
	// join lands before the read (and delete keeps the worktree) or after
	// teardown (and the join recreates it).
	refcountHandled := false
	// sharersRemain is set when other agents still share this agent's
	// worktree; its entry then belongs to them and is left alone.
	sharersRemain := false
	if repoRoot != "" {
		lockErr := provision.WithSharerLock(context.Background(), repoRoot, layout.sharedBaseIsRepo, false, func(context.Context) error {
			// Do NOT silently swallow registry errors and fall through to the legacy
			// path — that path could delete the shared worktree out from under live
			// joiners. On a real registry I/O error, fail loudly instead.
			var branch, registeredKey string
			found := false
			for _, key := range sharerKeys(sharerKey, agentName) {
				b, _, ok, findErr := provision.FindBranchForAgent(repoRoot, resolvedProjectDir, key)
				if findErr != nil {
					return fmt.Errorf("delete: FindBranchForAgent for %s: %w", key, findErr)
				}
				if ok {
					branch, registeredKey, found = b, key, true
					break
				}
			}
			if found {
				// The start-failure cleanup removes only a worktree at the
				// key's own path (DeleteStartFailureFiles); nil means no
				// such restriction.
				var ownOnly []string
				if startFailure {
					ownOnly = startFailureOwnWorktreePaths(layout, resolvedProjectDir, registeredKey, agentName)
				}
				handled, err := teardownSharer(repoRoot, resolvedProjectDir, branch, registeredKey, removeBranch, force, ownOnly, guard)
				if handled.branchDeleted {
					branchDeleted = true
				}
				if err != nil {
					return err
				}
				sharersRemain = handled.sharersRemain
				if handled.worktreePath != "" {
					ownWorktreePaths = append(ownWorktreePaths, handled.worktreePath)
				}
				refcountHandled = true
			}
			return nil
		})
		if lockErr != nil {
			return branchDeleted, lockErr
		}
	}

	if !sharersRemain {
		ownWorktreePaths = append(ownWorktreePaths, sharedBaseWorktrees...)
	}

	// Worktree-per-agent: remove the agent's worktree from the shared base.
	// The worktree lives at <projectDir>/workspace/worktrees/<agentName>,
	// separate from the agent config dir under agents/.
	// Skip when the refcount path already handled removal/detach.
	if worktreeDir != "" && !refcountHandled {
		if _, err := guard.check(worktreeDir); err != nil {
			return branchDeleted, fmt.Errorf("delete: %w", err)
		}
		if _, err := os.Stat(filepath.Join(worktreeDir, ".git")); err == nil {
			util.Debugf("delete: removing worktree-per-agent workspace at %s", worktreeDir)
			worktreeStart := time.Now()
			if deleted, err := removeWorktree(repoRoot, worktreeDir, repoRoot, branchToDelete(removeBranch, api.Slugify(agentName))); err == nil {
				if deleted {
					branchDeleted = true
				}
				util.Debugf("delete: worktree-per-agent removal completed in %v (branch deleted: %v)", time.Since(worktreeStart), deleted)
			} else {
				util.Debugf("delete: worktree-per-agent removal failed in %v: %v", time.Since(worktreeStart), err)
				if !errors.Is(err, util.ErrPathNotContained) {
					if rmErr := guard.removeAll(worktreeDir); rmErr != nil {
						return branchDeleted, fmt.Errorf("delete: remove worktree %s: %w", worktreeDir, rmErr)
					}
				}
			}
		} else if err := guard.removeAll(worktreeDir); err != nil {
			return branchDeleted, fmt.Errorf("delete: remove worktree directory %s: %w", worktreeDir, err)
		}
	}

	for _, dir := range agentsDirs {
		agentDir := filepath.Join(dir, agentName)
		agentWorkspace := filepath.Join(agentDir, "workspace")
		if !sharersRemain {
			ownWorktreePaths = append(ownWorktreePaths, agentWorkspace)
		}
		if _, err := os.Stat(agentDir); err != nil {
			continue
		}

		// Check if it's a worktree before trying to remove it.
		// Skip when the refcount path already handled removal/detach —
		// the shared worktree must not be removed while other sharers remain.
		if !refcountHandled && !emptyPerAgent {
			if _, err := os.Stat(filepath.Join(agentWorkspace, ".git")); err == nil {
				if _, err := guard.check(agentWorkspace); err != nil {
					return branchDeleted, fmt.Errorf("delete: %w", err)
				}
				util.Debugf("delete: removing workspace at %s", agentWorkspace)
				worktreeStart := time.Now()
				if deleted, err := removeWorktree(agentDir, agentWorkspace, repoRoot, branchToDelete(removeBranch, api.Slugify(agentName))); err == nil {
					if deleted {
						branchDeleted = true
					}
					util.Debugf("delete: worktree removal completed in %v (branch deleted: %v)", time.Since(worktreeStart), deleted)
				} else {
					util.Debugf("delete: worktree removal failed in %v: %v", time.Since(worktreeStart), err)
					if !errors.Is(err, util.ErrPathNotContained) {
						if rmErr := guard.removeAll(agentWorkspace); rmErr != nil {
							return branchDeleted, fmt.Errorf("delete: remove workspace %s: %w", agentWorkspace, rmErr)
						}
					}
				}
			}
		}

		dirsToDelete = append(dirsToDelete, agentDir)
	}

	if globalWorkspaceDir != "" {
		if _, err := os.Stat(globalWorkspaceDir); err == nil {
			dirsToDelete = append(dirsToDelete, globalWorkspaceDir)
		}
	}

	// Remove stale records of this agent's own worktree. This handles cases
	// where the workspace directory was removed (e.g. by the fallback removal
	// above, or a previous incomplete cleanup) but its git worktree record
	// was not unregistered. Only this agent's paths are targeted, and an
	// entry whose directory still exists is left alone. There is no
	// repository-wide prune: it would also drop the entries of other
	// worktrees whose directories are missing or unreadable from this
	// process (ptone/scion#5060).
	if repoRoot != "" {
		for _, p := range ownWorktreePaths {
			if err := util.RemoveWorktreeEntryIn(repoRoot, p); err != nil {
				slog.Warn("delete: could not remove the worktree entry", "agent_id", agentName, "path", p, "error", err)
			}
		}

		// If the branch wasn't already deleted via RemoveWorktree (e.g. because
		// the workspace .git file didn't exist), try to delete it by name.
		// Skip when refcount handled teardown — branch lifecycle is managed
		// by the refcount path (last-sharer removes; others detach).
		if removeBranch && !branchDeleted && !refcountHandled {
			branchName := api.Slugify(agentName)
			if util.DeleteBranchIn(repoRoot, branchName) {
				branchDeleted = true
				util.Debugf("delete: deleted branch %s via fallback", branchName)
			}
		}
	}

	// Phase 2: directory removal.
	for _, agentDir := range dirsToDelete {
		if _, err := guard.check(agentDir); err != nil {
			return branchDeleted, fmt.Errorf("delete: %w", err)
		}
		// ProvisionAgent's worktree-mode layout nests an agent's worktree at
		// agentDir/workspace — for the creator of a shared branch (the
		// ProvisionAgent attach-to-existing-worktree case), this is the SAME
		// physical worktree another live sharer may still be using. The
		// refcount path above already decided whether that worktree may be
		// removed (skipping it here via refcountHandled when other sharers
		// remain); a blanket RemoveAllSafe(agentDir) would ignore that
		// decision and destroy it anyway, since it has no notion of a
		// worktree being nested inside the directory it's asked to remove.
		// If workspace/ is still a live worktree at this point, clean up
		// everything else in agentDir but leave it in place. An
		// empty-per-agent workspace owns no worktree and is removed with
		// agentDir even when it contains a .git.
		workspaceStillLive := false
		if _, err := os.Stat(filepath.Join(agentDir, "workspace", ".git")); err == nil && !emptyPerAgent {
			workspaceStillLive = true
		}
		if workspaceStillLive {
			entries, err := os.ReadDir(agentDir)
			if err != nil {
				return branchDeleted, fmt.Errorf("read agent directory %s: %w", agentDir, err)
			}
			for _, e := range entries {
				if e.Name() == "workspace" {
					continue
				}
				// Classified by its directory and name: a symlink
				// here is unlinked, never followed (removeAllLeaf).
				if err := guard.removeAllLeaf(filepath.Join(agentDir, e.Name())); err != nil {
					if errors.Is(err, ErrAgentFilesDeleteRefused) {
						return branchDeleted, fmt.Errorf("delete: %w", err)
					}
					return branchDeleted, fmt.Errorf("failed to remove agent directory entry: %w", err)
				}
			}
			util.Debugf("delete: preserved shared workspace, removed other entries in: %s", agentDir)
			continue
		}
		util.Debugf("delete: removing directory: %s", agentDir)
		removeStart := time.Now()
		if err := guard.removeAll(agentDir); err != nil {
			util.Debugf("delete: removal failed in %v: %v", time.Since(removeStart), err)
			if errors.Is(err, ErrAgentFilesDeleteRefused) {
				return branchDeleted, fmt.Errorf("delete: %w", err)
			}
			return branchDeleted, fmt.Errorf("failed to remove agent directory: %w", err)
		}
		util.Debugf("delete: removal completed in %v", time.Since(removeStart))
	}

	// Phase 3: remove the external per-agent state directory (git project split
	// storage). For worktree-mode agents this contains only home/. For
	// shared-workspace agents this also contains prompt.md and scion-agent.json
	// (relocated to keep siblings from seeing them via the shared /workspace
	// mount — see .design/hub-shared-workspace-isolation.md). RemoveAll on the
	// dir handles both layouts.
	//
	// In podman rootless mode, files created as root inside the container are
	// owned by a mapped subuid on the host, making them inaccessible to the
	// normal user. When the removal fails with a permission error or
	// ENOTEMPTY, the unix build retries it with `podman unshare rm -rf`,
	// which enters the user namespace where the mapped UIDs are accessible
	// (retryRemovalInUserNamespace). Any other failure, and any failure the
	// retry cannot clear, is returned.
	//
	// The state dir resolved from the Hub project ID (hubAgentDir) is
	// removed the same way: it holds a shared-workspace agent's state and
	// no worktree. The guard trusts it as one of the agent's own
	// directories (it is passed to the guard above).
	for _, extDir := range []string{externalAgentDir, hubAgentDir} {
		if extDir == "" {
			continue
		}
		if _, err := os.Stat(extDir); err == nil {
			extRemove, err := guard.check(extDir)
			if err != nil {
				return branchDeleted, fmt.Errorf("delete: %w", err)
			}
			util.Debugf("delete: removing external agent state dir: %s", extDir)
			if err := guard.removeAll(extDir); err != nil {
				if err := retryRemovalInUserNamespace(extRemove, err); err != nil {
					return branchDeleted, fmt.Errorf("delete: remove external agent state dir %s: %w", extDir, err)
				}
			}
		}
	}

	return branchDeleted, nil
}

// validateSharerKey returns the sharer key agentName's files are deleted
// (and a forced move's rollback checked) under: sharerKey, or agentName
// when it is "". The key is joined onto the shared base's worktrees
// directory as the name is joined onto the agent directories, so a key
// other than the name is held to the same rule (checkAgentDirContained).
// DeleteHubAgentFiles and CheckMoveMarkers both validate through it, so
// the delete and its guard accept exactly the same keys. agentName must
// already have passed checkAgentDirContained.
func validateSharerKey(projectPath, agentName, sharerKey string) (string, error) {
	if sharerKey == "" {
		return agentName, nil
	}
	if sharerKey != agentName {
		if _, err := checkAgentDirContained(projectPath, sharerKey, false); err != nil {
			return "", fmt.Errorf("sharer key: %w", err)
		}
	}
	return sharerKey, nil
}

// sharerKeys returns the keys an agent may be registered under in a
// worktree-per-agent shared base: its sharer key and, when different, its
// name (see DeleteHubAgentFiles).
func sharerKeys(sharerKey, agentName string) []string {
	if sharerKey == agentName {
		return []string{agentName}
	}
	return []string{sharerKey, agentName}
}

// sharerTeardown is what teardownSharer did.
type sharerTeardown struct {
	// sharersRemain is set when other agents still share the worktree.
	sharersRemain bool
	// worktreePath is the last sharer's worktree path, whose git entry the
	// caller may remove once its directory is gone; "" otherwise.
	worktreePath  string
	branchDeleted bool
}

// teardownSharer removes key from the sharer registry entry of branch in
// the repository at repoRoot.
//
// While other sharers remain, the registry entry is rewritten atomically
// without key and the worktree is left alone.
//
// For the last sharer the order is: remove the worktree directory, check
// that it is gone, remove git's entry for that worktree only (never a
// repository-wide prune, ptone/scion#5060), and only then remove the
// registry entry. When the removal or the entry removal fails, it returns
// the error with the registry entry still in place, so a retry finds the
// worktree registered and completes the teardown; a worktree or entry that
// is already gone counts as removed.
//
// A recorded worktree path that is empty or not of a scion-created shape,
// or one that resolves outside repoRoot (util.ErrPathNotContained), is
// never removed: the registry entry is removed and the worktree left in
// place, as no retry could remove it either.
//
// With removeBranch, the registry branch is passed to the removal, which
// deletes it only when the worktree is on it. It is deleted by name only
// when the removal was refused (util.ErrPathNotContained); a successful
// removal that kept the branch (the worktree was off it, or already gone)
// keeps it.
//
// A non-nil ownOnly (the start-failure cleanup) restricts the last
// sharer's removal to a worktree recorded at one of those paths
// (isOwnWorktreePath); any other worktree is left in place and key is
// only unregistered. A nil ownOnly changes nothing.
func teardownSharer(repoRoot, projectDir, branch, key string, removeBranch, force bool, ownOnly []string, guard *agentFilesGuard) (sharerTeardown, error) {
	var out sharerTeardown
	sharers, wtPath, err := provision.ListSharers(repoRoot, projectDir, branch)
	if err != nil {
		return out, fmt.Errorf("delete: ListSharers for branch %s: %w", branch, err)
	}
	others := 0
	for _, s := range sharers {
		if s != key {
			others++
		}
	}
	unregister := func() ([]string, error) {
		remaining, _, err := provision.UnregisterSharer(repoRoot, projectDir, branch, key)
		if err != nil {
			return nil, fmt.Errorf("delete: UnregisterSharer for branch %s agent %s: %w", branch, key, err)
		}
		return remaining, nil
	}
	if others > 0 {
		remaining, err := unregister()
		if err != nil {
			return out, err
		}
		if len(remaining) > 0 {
			util.Debugf("delete: %d sharers remain for branch %s, detaching agent %s", len(remaining), branch, key)
			out.sharersRemain = true
			return out, nil
		}
		// The other sharers unregistered meanwhile and UnregisterSharer
		// removed the entry; as before, the worktree is this agent's to
		// remove below.
	}

	// Last sharer. Re-check wtPath's unresolved/lexical form against a
	// scion-created shape immediately before acting on it. This is
	// deliberately a LEXICAL check, not a new EvalSymlinks anchor for the
	// removal step below — the resolved-containment check inside
	// util.RemoveWorktree stays anchored at repoRoot (see its own doc
	// comment on why narrowing that anchor to a per-marker subdirectory
	// would let a symlinked intermediate component pass through unchecked).
	if wtPath != "" && !provision.WorktreePathIsScionCreated(repoRoot, projectDir, wtPath) {
		slog.Warn("delete: worktree path no longer matches a scion-created shape at removal time; skipping worktree removal",
			"agent_id", key, "branch", branch, "path", wtPath)
		wtPath = ""
	}
	if wtPath == "" {
		// The registry read boundary (pkg/provision.readMarker) already
		// fails closed on an out-of-tree/relative/empty WorktreePath,
		// discarding the whole marker. There is no validated in-tree path
		// to remove — do not guess one.
		slog.Warn("delete: no valid worktree path for last sharer; skipping worktree removal",
			"agent_id", key, "branch", branch)
		if others == 0 {
			if _, err := unregister(); err != nil {
				return out, err
			}
		}
		return out, nil
	}

	// The start-failure cleanup (ownOnly non-nil) removes a worktree only
	// at the key's own path; any other worktree, one the start joined, is
	// left in place and the key only unregistered (DeleteStartFailureFiles).
	if ownOnly != nil && !isOwnWorktreePath(wtPath, ownOnly) {
		slog.Info("delete: start-failure cleanup keeps a worktree it did not create; unregistering only",
			"agent_id", key, "branch", branch, "path", wtPath)
		if others == 0 {
			if _, err := unregister(); err != nil {
				return out, err
			}
		}
		return out, nil
	}

	util.Debugf("delete: last sharer for branch %s, removing worktree at %s", branch, wtPath)
	// The last sharer removes the shared worktree, which the registry and
	// the shape check above establish is scion's, not the project's. A
	// worktree directory that is already gone has nothing on disk to check
	// or remove; RemoveWorktree then returns at once. Any other Lstat result
	// goes through the guard.
	if _, lerr := os.Lstat(wtPath); !errors.Is(lerr, fs.ErrNotExist) {
		if _, err := guard.check(wtPath, wtPath); err != nil {
			return out, fmt.Errorf("delete: %w", err)
		}
	}
	worktreeStart := time.Now()
	rmWorktree := removeWorktree
	rmWorktreeEntry := removeWorktreeEntry
	if force {
		rmWorktree = removeWorktreeForced
		rmWorktreeEntry = removeWorktreeEntryForced
	}
	deleted, rmErr := rmWorktree(repoRoot, wtPath, repoRoot, branchToDelete(removeBranch, branch))
	switch {
	case rmErr == nil:
		util.Debugf("delete: shared worktree removal completed in %v (branch deleted: %v)", time.Since(worktreeStart), deleted)
		out.branchDeleted = deleted
		// RemoveWorktreeEntryIn does nothing while the directory exists,
		// so the directory must be gone before the entry, and with it the
		// registry entry, can be removed.
		if _, lerr := os.Lstat(wtPath); !errors.Is(lerr, fs.ErrNotExist) {
			return out, fmt.Errorf("delete: the worktree at %s is still present after its removal; the sharer registry entry for branch %s is kept", wtPath, branch)
		}
		if err := rmWorktreeEntry(repoRoot, wtPath); err != nil {
			return out, fmt.Errorf("delete: remove the worktree entry for %s; the sharer registry entry for branch %s is kept: %w", wtPath, branch, err)
		}
	case errors.Is(rmErr, util.ErrPathNotContained):
		// The marker's WorktreePath passed the lexical read-boundary check
		// but resolves outside repoRoot once symlinks are followed (e.g. a
		// symlinked worktrees dir or leaf). Do NOT fall back to a raw
		// recursive removal — that is exactly what this check exists to
		// prevent. No retry could remove it either, so the entry goes.
		slog.Warn("delete: refusing fallback removal; worktree path does not resolve under repo root",
			"agent_id", key, "branch", branch, "path", wtPath, "repo_root", repoRoot)
		wtPath = ""
		// The removal could not run, so it deleted no branch: delete the
		// registry branch by name, as the legacy path does on a failed
		// removal. On success the removal's own decision stands: it
		// deletes the branch only when the worktree is on it, and a
		// worktree off that branch, or one already gone, keeps it.
		if removeBranch && deleteBranchByName(repoRoot, branch) {
			out.branchDeleted = true
			util.Debugf("delete: deleted branch %s by name after a refused worktree removal", branch)
		}
	default:
		util.Debugf("delete: shared worktree removal failed in %v: %v", time.Since(worktreeStart), rmErr)
		return out, fmt.Errorf("delete: remove the worktree at %s; the sharer registry entry for branch %s is kept: %w", wtPath, branch, rmErr)
	}
	if others == 0 {
		if _, err := unregister(); err != nil {
			return out, err
		}
	}
	out.worktreePath = wtPath
	return out, nil
}

// hubStateDirToRemove returns the agent's state directory as lookup
// resolves it from hubProjectID (agentStateDir: config.AgentDirForProject
// with the shared-workspace root), for deleteAgentFiles to remove besides
// the directories it removes anyway. The external dir from the project-id
// marker (externalAgentDir) and <projectDir>/agents/<agentName> are
// removed anyway, so when the directory is one of them it returns "", as
// it does for an empty hubProjectID or a directory that cannot be resolved.
func hubStateDirToRemove(projectDir, agentName, hubProjectID, externalAgentDir string) string {
	if hubProjectID == "" {
		return ""
	}
	dir, err := config.AgentDirForProject(projectDir, agentName, true, hubProjectID)
	if err != nil {
		return ""
	}
	if externalAgentDir != "" && sameDir(dir, externalAgentDir) {
		return ""
	}
	if sameDir(dir, filepath.Join(projectDir, "agents", agentName)) {
		return ""
	}
	return dir
}

// persistedEmptyPerAgent reports whether the agent's persisted
// scion-agent.json (in any of its agent dirs, or the external per-agent state
// dir) records the empty-per-agent workspace mode.
func persistedEmptyPerAgent(agentsDirs []string, externalAgentDir, agentName string) bool {
	candidates := make([]string, 0, len(agentsDirs)+1)
	for _, dir := range agentsDirs {
		candidates = append(candidates, filepath.Join(dir, agentName))
	}
	if externalAgentDir != "" {
		candidates = append(candidates, externalAgentDir)
	}
	for _, dir := range candidates {
		if !config.ScionAgentConfigExists(dir) {
			continue
		}
		if cfg, err := (&config.Template{Path: dir}).LoadConfig(); err == nil && cfg != nil && cfg.EmptyPerAgentWorkspace {
			return true
		}
	}
	return false
}

// migrateLegacyAgentState moves prompt.md, scion-agent.json and the
// shared-dir storage record from the legacy in-project location to the
// external (shared-workspace) location for agents provisioned before
// per-agent state was relocated. The legacy
// directory is removed if it ends up empty (it shouldn't contain anything
// else for shared-workspace agents — there is no per-agent worktree).
//
// Best-effort: errors are logged but do not abort provisioning. A miss here
// only means the in-project copy lingers (still readable by siblings until the
// agent re-provisions); it does not corrupt the new location.
func migrateLegacyAgentState(legacyDir, externalDir string) {
	moveFile := func(name string) {
		legacyPath := filepath.Join(legacyDir, name)
		if _, err := os.Stat(legacyPath); err != nil {
			return
		}
		externalPath := filepath.Join(externalDir, name)
		if _, err := os.Stat(externalPath); err == nil {
			// External already populated — discard the in-project residue.
			_ = os.Remove(legacyPath)
			return
		}
		if err := ensureAgentStateDir(externalDir); err != nil {
			util.Debugf("migrateLegacyAgentState: mkdir %s: %v", externalDir, err)
			return
		}
		if err := os.Rename(legacyPath, externalPath); err != nil {
			util.Debugf("migrateLegacyAgentState: rename %s -> %s: %v", legacyPath, externalPath, err)
		}
	}
	moveFile("prompt.md")
	moveFile("scion-agent.json")
	moveFile(legacySharedDirStorageRecordFile)
	// Remove the legacy dir if empty (best effort; non-empty leftovers like a
	// stale workspace/ shell are left in place to avoid surprising deletes).
	_ = os.Remove(legacyDir)
}

// StopProjectContainers finds and removes containers belonging to the given project
// that match the provided agent names. This is used during project pruning to
// clean up containers before removing the project config directory.
func StopProjectContainers(ctx context.Context, mgr Manager, projectName string, agentNames []string) []string {
	containers, err := mgr.List(ctx, map[string]string{
		"scion.agent":            "true",
		projectkeys.LabelProject: projectName,
	})
	if err != nil {
		util.Debugf("StopProjectContainers: failed to list containers for project %s: %v", projectName, err)
		return nil
	}

	nameSet := make(map[string]bool, len(agentNames))
	for _, n := range agentNames {
		nameSet[n] = true
	}

	var stopped []string
	for _, c := range containers {
		agentName := c.Labels["scion.name"]
		if agentName == "" {
			agentName = strings.TrimPrefix(c.Name, "/")
		}
		if !nameSet[agentName] || c.ContainerID == "" {
			continue
		}
		util.Debugf("StopProjectContainers: removing container %s (agent %s, project %s)", c.ContainerID, agentName, projectName)
		// Use Delete with deleteFiles=false — we only want to remove the container,
		// not the filesystem artifacts (those will be removed by RemoveProjectConfig).
		if _, err := mgr.DeleteTarget(ctx, agentName, "", runtime.RunRef{ID: c.ContainerID, RunID: c.RunID}, false, "", false); err != nil {
			util.Debugf("StopProjectContainers: failed to remove container for agent %s: %v", agentName, err)
		} else {
			stopped = append(stopped, agentName)
		}
	}
	return stopped
}

// buildProvisionContext wires the api.Context* values shared by Provision and
// Reprovision, and injects an explicit HarnessAuth override into the inline
// config so it is applied before the harness's own Provision() logic runs
// (which reads auth_selectedType to decide which env vars to inject into
// scion-agent.json). Extracted so a context value either one
// needs cannot be added to just one of them by accident.
func buildProvisionContext(ctx context.Context, opts api.StartOptions) (context.Context, *api.ScionConfig) {
	if opts.BrokerMode {
		ctx = api.ContextWithBrokerMode(ctx)
	}
	if opts.HostedMode {
		ctx = api.ContextWithHostedMode(ctx)
	}
	if opts.GitClone != nil {
		ctx = api.ContextWithGitClone(ctx, opts.GitClone)
	}
	ctx = contextWithClonePerAgentWorkspace(ctx, opts)
	if opts.FreshProvision {
		ctx = api.ContextWithFreshProvision(ctx)
	}
	if opts.MoveReincarnationID != "" {
		ctx = withMoveReincarnationID(ctx, opts.MoveReincarnationID)
	}
	if opts.WorkspaceSource != "" {
		ctx = api.ContextWithWorkspaceSource(ctx, opts.WorkspaceSource)
	}
	if opts.SharedWorkspace {
		ctx = api.ContextWithSharedWorkspace(ctx)
		if gc := opts.SharedWorkspaceClone; gc != nil {
			ctx = api.ContextWithGitTokenRemote(ctx, gc.TokenRemote)
		}
	}
	ctx = api.ContextWithHubProjectID(ctx, opts.HubProjectID)
	if opts.EmptyPerAgentWorkspace {
		ctx = api.ContextWithEmptyPerAgentWorkspace(ctx)
	}
	if opts.HarnessConfigPath != "" {
		ctx = api.ContextWithHarnessConfigPath(ctx, opts.HarnessConfigPath)
	}
	if opts.TemplateName != "" {
		ctx = api.ContextWithTemplateName(ctx, opts.TemplateName)
	}
	if opts.TemplateContentHash != "" {
		ctx = api.ContextWithTemplateContentHash(ctx, opts.TemplateContentHash)
	}
	if opts.HarnessConfigContentHash != "" {
		ctx = api.ContextWithHarnessConfigContentHash(ctx, opts.HarnessConfigContentHash)
	}
	if opts.Env != nil && opts.Env["SCION_JIRA_ENABLED"] == "true" {
		ctx = contextWithJiraEnabled(ctx)
	}
	inlineCfg := opts.InlineConfig
	if opts.HarnessAuth != "" {
		// Copy rather than mutate opts.InlineConfig in place: it is a
		// pointer the caller owns (and, for Preflight, goes on to pass
		// unchanged into Manager.Start), so writing AuthSelectedType
		// directly into it would carry this function's derived value back
		// into the caller's config.
		cfgCopy := api.ScionConfig{}
		if inlineCfg != nil {
			cfgCopy = *inlineCfg
		}
		cfgCopy.AuthSelectedType = opts.HarnessAuth
		inlineCfg = &cfgCopy
	}
	return ctx, inlineCfg
}

// provisionFinish is Provision's call of finishProvision, replaceable in
// tests to fail a create after GetAgent has made the agent directory.
var provisionFinish = (*AgentManager).finishProvision

// finishProvision performs the steps common to Provision and Reprovision once
// the agent's on-disk config exists: persist the lightweight agent-config
// status file, (re-)stage the project pre-start hook, and persist an explicit
// HarnessAuth override onto scion-agent.json. Extracted (the same
// argument the design makes for deriveAgentConfig) so a future change to any
// of these three steps cannot silently apply to only one of the two callers.
func (m *AgentManager) finishProvision(opts api.StartOptions, agentDir, agentHome string, cfg *api.ScionConfig) error {
	_ = UpdateAgentConfig(opts.Name, opts.ProjectPath, "created", m.Runtime.Name(), opts.Profile)

	// Re-stage the project-level pre-start hook. Called unconditionally: an
	// empty script removes any previously staged file, so a hook that no
	// longer applies (e.g. deactivated between generations, or on a
	// first-time resume) cannot survive on a reused agent home.
	// Defence in depth (security audit H3 / ptone/scion#8812 I1): shell
	// execution containers never stage a project/hub pre-start hook; forcing
	// an empty script also clears any stale staged file.
	preStartHookScript := opts.ProjectPreStartHookScript
	if opts.HarnessConfig == config.ShellHarnessConfigName ||
		(cfg != nil && (cfg.HarnessConfig == config.ShellHarnessConfigName || cfg.Harness == config.ShellHarnessConfigName)) {
		preStartHookScript = ""
	}
	if err := harness.WriteProjectPreStartHook(agentHome, preStartHookScript); err != nil {
		return fmt.Errorf("stage project pre-start hook: %w", err)
	}

	// Stage create-only HomeFiles under .scion/ in the newly provisioned agent
	// home. Never written on resume or reprovision (opts.FreshProvision is
	// false on both).
	if opts.FreshProvision && !opts.Resume && len(opts.HomeFiles) > 0 {
		if err := writeProvisionHomeFiles(agentHome, opts.HomeFiles); err != nil {
			return fmt.Errorf("stage create home files: %w", err)
		}
	}

	// Persist harness auth override to the on-disk config (for sciontool).
	// The auth type was already applied via inlineConfig in
	// buildProvisionContext, but we re-write to ensure the final file
	// reflects the override.
	if opts.HarnessAuth != "" && cfg != nil {
		cfg.AuthSelectedType = opts.HarnessAuth
		// cfg carries the environment values ProvisionAgent merged in for
		// its caller; the file keeps the agent's own (ptone/scion#4561).
		// Likewise for the default limits (ptone/scion#623).
		persisted := cfg
		if env, ok := readPersistedAgentEnvironment(agentDir); ok {
			persisted = withEnvironment(cfg, env)
		}
		if limits, ok := readPersistedAgentLimits(agentDir); ok {
			persisted = withLimits(persisted, limits)
		}
		if ownEnvVars, ok := readPersistedAgentEnv(agentDir); ok {
			persisted = withOwnEnv(persisted, ownEnvVars)
		}
		cfgData, marshalErr := json.MarshalIndent(persisted, "", "  ")
		if marshalErr == nil {
			if err := WriteAgentConfigFile(agentDir, cfgData); err != nil {
				slog.Warn("agent config not updated with the harness auth override", "agent_dir", agentDir, "error", err)
			}
		}
	}
	return nil
}

// containerIsRunning reports whether a container named scion.name=name is
// currently running, per the runtime's own status string
// (phaseFromContainerStatus maps "Up ..."/"running" to "running"). Used by
// Reprovision's running-container precondition check (design §3.4 Amendment
// A2). A List error is not treated as "not running" by the caller — see the
// call site's comment.
//
// Agent names are unique only within a project, so entries that belong to
// another project on the same broker are skipped: otherwise a running agent
// with the same name elsewhere would make every reprovision of this one
// refuse. The scoping is a post-filter (mayBeProjectsEntry), not a runtime
// label filter, so it fails closed: an entry whose project cannot be told
// (legacy labels, project ID only on AgentInfo, or no project info at all)
// still counts as this agent's container.
func (m *AgentManager) containerIsRunning(ctx context.Context, name, projectName, projectID string) (bool, error) {
	agents, err := m.listRuntime(ctx, map[string]string{"scion.name": name})
	if err != nil {
		return false, err
	}
	for _, a := range agents {
		if !mayBeProjectsEntry(a, projectName, projectID) {
			continue
		}
		if a.Name == name || strings.TrimPrefix(a.Name, "/") == name || strings.EqualFold(a.Name, name) {
			if strings.EqualFold(a.Phase, "running") {
				return true, nil
			}
		}
	}
	return false, nil
}

// mayBeProjectsEntry reports whether an entry may belong to the project, for
// the running-container check above. That check refuses when in doubt, so it
// skips only entries positively identified as another project's: by a
// project ID (label, then field) that differs from projectID, or, when the
// request or the entry has no ID, by a project name (label, then field) that
// differs from projectName. Every other entry, including one with no project
// information at all, counts. This is deliberately not matchAgentProject,
// which decides which entry an operation may act on and so accepts only
// entries proven to be the project's.
func mayBeProjectsEntry(a api.AgentInfo, projectName, projectID string) bool {
	if projectID != "" {
		if labelProjectID := projectkeys.ProjectIDFromLabels(a.Labels); labelProjectID != "" {
			return labelProjectID == projectID
		}
		if a.ProjectID != "" {
			return a.ProjectID == projectID
		}
	}
	if projectName != "" {
		if labelProject := projectkeys.ProjectNameFromLabels(a.Labels); labelProject != "" {
			return labelProject == projectName
		}
		if a.Project != "" {
			return a.Project == projectName
		}
	}
	return true
}

// ErrReprovisionRefused wraps every refusal Reprovision returns (design §3.4
// Amendment A4.2): the workspace preconditions and the running-container
// check. Callers can match it with errors.Is to distinguish "the primitive
// refused to run" from any other failure — the runtime broker handler maps
// it to 409, and the reincarnate worker records the reason on the
// AgentReincarnation record either way.
var ErrReprovisionRefused = errors.New("reprovision refused")

// Reprovision re-renders an existing agent's on-disk configuration
// (scion-agent.json, agent-info.json, home dotfiles, and skills) from the
// current template/harness-config catalog, for a `scion reincarnate` request
// (design §3.4, Amendments A2 and A23). Unlike Provision, it always calls
// ProvisionAgent directly rather than through GetAgent's "agent dir already
// exists → keep the persisted config" branch: reincarnation's entire point is
// to replace that persisted config with a freshly resolved one.
//
// Reprovision accepts two workspace modes, gated by api.ReincarnateEligible:
//   - clone-per-agent: opts.GitClone != nil, with an existing real clone on
//     disk.
//   - explicit mount (design §3.4 Amendment A23): opts.GitClone == nil and a
//     non-empty opts.Workspace — shared-workspace and hub-managed projects.
//     The agent directory and the workspace path must already exist;
//     Reprovision never creates either.
//   - empty-per-agent (miller79/scion#167): opts.EmptyPerAgentWorkspace with
//     no GitClone, Workspace or shared workspace. The agent must have been
//     created empty-per-agent (persisted scion-agent.json), and its private
//     <agentDir>/workspace must already exist as a real directory (not a
//     symlink); it is reused in place with its content, never created or
//     cleared. Refused unless the runtime is local-disk
//     (api.IsLocalDiskRuntime).
//
// Preconditions are enforced here rather than merely documented (design §3.4
// Amendments A2.1/A2.4 and A23), before ProvisionAgent ever runs:
// ProvisionAgent's worktree-creation branch removes and recreates the
// agent's workspace directory whenever its branch lookups find no existing
// worktree (those lookups once ran against the process CWD, which on a
// broker is outside the repo; they now run against the project repository,
// ptone/scion#4439) — so calling it for a clone-per-agent agent without
// first confirming a real, existing clone risks os.RemoveAll on a live
// worktree-per-agent workspace, destroying uncommitted work. Likewise,
// ProvisionAgent unconditionally creates the agent directory (os.MkdirAll)
// before it even looks at the workspace mode, so the explicit-mount case
// needs its own existence checks to avoid silently standing up a fresh,
// empty agent directory for a name that was never actually provisioned.
// Phase 4 may replace the clone-per-agent refusal with a proper "workspace
// exists → reuse as-is" branch.
//
// Once past those checks, Reprovision never touches:
//   - the agent's workspace, clone-per-agent or explicit-mount (ProvisionAgent's
//     git-clone branch leaves an existing real clone in place; the
//     explicit-mount branch only mounts the path Reprovision already verified
//     exists — it never creates, clones, pulls, resets, or removes it);
//   - the agent's branch;
//   - unrelated files already in the agent's home directory (only files the
//     template/harness-config/platform-skill layers themselves own are
//     overlaid — see ContextWithReprovision's ForceOverwrite wiring for
//     platform skills specifically), unless opts.ResetHome asks for the home
//     to be reset: then the whole home is moved aside after the checks and
//     rebuilt fresh (resetAgentHome);
//   - a sibling agent's directory (both branches resolve strictly this
//     agent's own agentDir via checkAgentDirContained/CheckAgentDirContained).
func (m *AgentManager) Reprovision(ctx context.Context, opts api.StartOptions) (_ *api.ScionConfig, err error) {
	ctx = m.withWorkspaceLock(ctx)
	ctx = contextWithAgentRuntime(ctx, m.runtimeName())
	hasGitClone := opts.GitClone != nil
	if !api.ReincarnateEligible(hasGitClone, opts.Workspace, opts.EmptyPerAgentWorkspace) {
		return nil, fmt.Errorf("%w: agent %q is neither clone-per-agent, empty-per-agent, nor has an explicit workspace; reincarnate currently supports those workspace modes only", ErrReprovisionRefused, opts.Name)
	}
	if opts.ResetHome && !api.ValidResetHomeID(opts.ResetHomeID) {
		return nil, fmt.Errorf("%w: a home reset needs a valid reset ID (got %q)", ErrReprovisionRefused, opts.ResetHomeID)
	}
	// Empty-per-agent combined with another workspace source is
	// contradictory. ProvisionAgent refuses it too, but with an untyped
	// error (a 500 at the broker); refusing here keeps it a typed 409.
	if opts.EmptyPerAgentWorkspace && (hasGitClone || opts.Workspace != "" || opts.SharedWorkspace) {
		return nil, fmt.Errorf("%w: agent %q is empty-per-agent but the request also names a git clone, workspace path or shared workspace", ErrReprovisionRefused, opts.Name)
	}

	projectDir, pdErr := config.GetResolvedProjectDir(opts.ProjectPath)
	if pdErr != nil {
		return nil, fmt.Errorf("reprovision: resolve project dir: %w", pdErr)
	}

	// agentDir is resolved and existence-checked up front, for both
	// branches, instead of derived after ProvisionAgent returns: the
	// explicit-mount branch does not set its returned workspace to
	// agentDir/workspace (see ProvisionAgent's Case 1), so there is no
	// single after-the-fact derivation that works for both modes. It is
	// resolved exactly as ProvisionAgent resolves it below (withAgentStateDir
	// from the provisioning context: shared-workspace flag, hub project ID,
	// strict in broker mode), so both read the same broker-side agent dir.
	provCtx, _ := buildProvisionContext(ctx, opts)
	_, resolvedAgentDir, _, resolveErr := withAgentStateDir(provCtx, projectDir, opts.Name)
	if resolveErr != nil {
		return nil, fmt.Errorf("%w: %w", ErrReprovisionRefused, resolveErr)
	}
	var agentDir string

	if hasGitClone {
		agentDir = resolvedAgentDir
		agentWorkspace := filepath.Join(agentDir, "workspace")
		// On a shared Layout a clone-per-agent clone is in the agent's
		// directory on the share (sharedLayoutAgentWorkspace), as
		// ProvisionAgent places it. Any other mode keeps agentDir/workspace.
		if isClonePerAgentStart(opts) {
			sharedWS, sharedErr := sharedLayoutAgentWorkspace(ctx, nil, projectDir, opts.Name, agentDir)
			if sharedErr != nil {
				return nil, fmt.Errorf("%w: %w", ErrReprovisionRefused, sharedErr)
			}
			if sharedWS != "" {
				agentWorkspace = sharedWS
			}
		}
		if info, statErr := os.Stat(filepath.Join(agentWorkspace, ".git")); statErr != nil || !info.IsDir() {
			return nil, fmt.Errorf("%w: agent %q has no existing git clone at %s; reincarnate does not create or recreate the workspace", ErrReprovisionRefused, opts.Name, agentWorkspace)
		}
	} else if opts.EmptyPerAgentWorkspace {
		dir, err := reprovisionEmptyPerAgentPreflight(ctx, projectDir, opts.Name, m.Runtime)
		if err != nil {
			return nil, err
		}
		agentDir = dir
	} else {
		// Design §3.4 Amendment A23: explicit-mount case. Confirm this is an
		// existing agent (the agent dir resolved above, via the os.Stat
		// below) and that the workspace path — absolute, or a
		// project-relative subdir exactly as ProvisionAgent's own
		// explicit-workspace branch accepts — already exists. A miss here is
		// refused as ErrReprovisionRefused (409) rather than left to
		// ProvisionAgent's untyped error (or, worse, ProvisionAgent silently
		// creating the missing piece).
		dir := resolvedAgentDir
		if info, statErr := os.Stat(dir); statErr != nil || !info.IsDir() {
			return nil, fmt.Errorf("%w: agent %q has no existing agent directory at %s; reincarnate does not create it", ErrReprovisionRefused, opts.Name, dir)
		}
		agentDir = dir

		if filepath.IsAbs(opts.Workspace) {
			if opts.HostedMode {
				if err := validateHostedAbsoluteWorkspace(ctx, opts.ProjectPath, projectDir, opts.Workspace); err != nil {
					return nil, fmt.Errorf("%w: %w", ErrReprovisionRefused, err)
				}
			}
			// Upstream review (GoogleCloudPlatform/scion#2037, comment
			// 4121261313): split the existence check from the directory
			// check, so a workspace path that exists but is a regular file
			// gets its own precise message instead of being reported as
			// "does not exist" -- the same split the relative-path branch
			// below already makes.
			info, statErr := os.Stat(opts.Workspace)
			if statErr != nil {
				return nil, fmt.Errorf("%w: agent %q workspace path does not exist: %s; reincarnate does not create it", ErrReprovisionRefused, opts.Name, opts.Workspace)
			}
			if !info.IsDir() {
				return nil, fmt.Errorf("%w: agent %q workspace path is not a directory: %s", ErrReprovisionRefused, opts.Name, opts.Workspace)
			}
		} else {
			// Upstream review (GoogleCloudPlatform/scion#2037, comment
			// 4121261307): LoadEffectiveSettings' error was previously
			// ignored. A load failure (e.g. a malformed settings.yaml) is a
			// real environment problem, not a "this reincarnation is
			// ineligible" refusal -- resolveProjectRoot would otherwise run
			// against a nil/stale *VersionedSettings and could silently
			// resolve the wrong project root, misjudging the relative
			// --workspace containment check below. Returned unwrapped (not
			// ErrReprovisionRefused), matching the resolve-project-dir error
			// a few lines above: this surfaces as the broker's generic 500,
			// not its typed 409 refusal, because it is not a precondition
			// refusal but an inability to evaluate the request at all. This
			// runs after the hub has already stopped the agent's container
			// (§3.7), same as every other precondition here; the
			// reincarnation is recorded failed with this error as the
			// reason, and the agent stays stopped until a retry.
			settings, _, err := config.LoadEffectiveSettingsFor(ctx, projectDir)
			if err != nil {
				return nil, fmt.Errorf("reprovision: load effective settings: %w", err)
			}
			projectRoot := resolveProjectRoot(settings, projectDir)
			resolved, err := resolveWorkspaceSubdir(projectRoot, opts.Workspace)
			if err != nil {
				return nil, fmt.Errorf("%w: %v", ErrReprovisionRefused, err)
			}
			// O2 (review p1b-r1): resolveWorkspaceSubdir already confirms
			// the resolved path exists, but not that it is a directory —
			// unlike the absolute-path branch above. A relative workspace
			// that resolves to a regular file must be refused the same way.
			if info, statErr := os.Stat(resolved); statErr != nil || !info.IsDir() {
				return nil, fmt.Errorf("%w: agent %q workspace path is not a directory: %s", ErrReprovisionRefused, opts.Name, resolved)
			}
		}
	}

	// A broker unreachable/unresponsive List error is logged and tolerated
	// (proceeding is the pre-fail-closed behavior; the hub is expected to
	// have stopped the container already), but an affirmative "yes, still
	// running" answer is always honored.
	//
	// The check is scoped to this agent's project (ptone/scion#5510). The
	// broker sets both HubProjectID and Env SCION_PROJECT_ID from the
	// dispatch's project ID; HubProjectID is read first and the Env value is
	// the fallback. The project name scopes entries or requests without an ID.
	reprovisionProjectID := opts.HubProjectID
	if reprovisionProjectID == "" && opts.Env != nil {
		reprovisionProjectID = opts.Env["SCION_PROJECT_ID"]
	}
	if running, err := m.containerIsRunning(ctx, opts.Name, config.GetProjectName(projectDir), reprovisionProjectID); err != nil {
		util.Debugf("reprovision: failed to check running state for %s, proceeding: %v", opts.Name, err)
	} else if running {
		return nil, fmt.Errorf("%w: agent %q container is still running; stop it first", ErrReprovisionRefused, opts.Name)
	}

	ctx, inlineCfg := buildProvisionContext(ctx, opts)
	ctx = api.ContextWithReprovision(ctx)

	// A home reset (a harness switch, ptone/scion#7757) moves the home
	// aside only now, after every precondition above has passed, so a
	// refusal leaves the home intact. ProvisionAgent then composes a fresh
	// home at the same path, exactly as for a create.
	if opts.ResetHome {
		resetHome := config.GetAgentHomePath(projectDir, opts.Name)
		if err := resetAgentHome(ctx, agentDir, resetHome, opts.ResetHomeID); err != nil {
			return nil, err
		}
		// From here on the previous home is gone: every failure says so.
		defer func() {
			if err != nil {
				err = homeResetAppliedError{err}
			}
		}()
		purgeResetHomeResidueAsync(ctx, filepath.Dir(resetHome))
	}

	agentHome, _, cfg, err := ProvisionAgent(ctx, opts.Name, opts.Template, opts.Image, opts.HarnessConfig, opts.ProjectPath, opts.Profile, "created", opts.Branch, opts.Workspace, inlineCfg)
	if err != nil {
		return cfg, err
	}

	if err := m.finishProvision(opts, agentDir, agentHome, cfg); err != nil {
		return cfg, err
	}

	// prompt.md must never hold the previous generation's task once the
	// disk is re-rendered for the new one (ptone/scion#3985). The new
	// generation's first task (the hub-built preamble plus handoff) is
	// still delivered by the subsequent DispatchAgentStart call, but if
	// that start never reaches this broker's Start (a timeout, a deferred
	// or failed start), a later task-less, non-resume start falls back to
	// prompt.md and would otherwise replay generation N's task. So stage
	// the request's task here, matching AppliedConfig.Task (the hub's own
	// restart source), or empty the file when the request carries none.
	// Staging does not deliver the task: prompt.md is only read by Start as
	// a fallback when its request has no task, and a start that carries
	// the same task overwrites the file with it and delivers it once.
	if err := writeReprovisionPrompt(agentDir, opts.Task); err != nil {
		return cfg, err
	}

	return withProvisionedImage(ctx, opts, agentDir, cfg)
}

// writeReprovisionPrompt replaces prompt.md in agentDir with task, or
// empties it when task is empty, so no earlier generation's task survives
// a reprovision.
func writeReprovisionPrompt(agentDir, task string) error {
	promptFile := filepath.Join(agentDir, "prompt.md")
	if err := os.WriteFile(promptFile, []byte(task), 0644); err != nil {
		return fmt.Errorf("reprovision: failed to write prompt.md: %w", err)
	}
	return nil
}

// reprovisionEmptyPerAgentPreflight runs Reprovision's empty-per-agent
// preconditions (miller79/scion#167) and returns the agent's directory. The
// agent's private workspace is reused in place, so it must already exist as
// a real directory: every check here runs before ProvisionAgent, whose
// MkdirAll would otherwise create a missing workspace. The workspace is
// <agentDir>/workspace, or on a shared Layout the agent's directory on the
// share (sharedLayoutAgentWorkspace, with ctx's runtime), where Start placed
// it and ProvisionAgent checks it. All refusals wrap ErrReprovisionRefused
// (409 at the broker).
func reprovisionEmptyPerAgentPreflight(ctx context.Context, projectDir, agentName string, rt runtime.Runtime) (string, error) {
	agentDir, err := CheckAgentDirContained(projectDir, agentName, false)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrReprovisionRefused, err)
	}
	if !persistedEmptyPerAgent([]string{filepath.Dir(agentDir)}, "", agentName) {
		return "", fmt.Errorf("%w: agent %q was not created empty-per-agent", ErrReprovisionRefused, agentName)
	}
	agentWorkspace := filepath.Join(agentDir, "workspace")
	sharedWS, err := sharedLayoutAgentWorkspace(ctx, nil, projectDir, agentName, agentDir)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrReprovisionRefused, err)
	}
	if sharedWS != "" {
		agentWorkspace = sharedWS
	}
	info, statErr := os.Lstat(agentWorkspace)
	if statErr != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", fmt.Errorf("%w: agent %q workspace missing or not a real directory at %s; reincarnate never recreates it", ErrReprovisionRefused, agentName, agentWorkspace)
	}
	// Defence in depth, on the same allow-list the hub gates on
	// (api.IsLocalDiskRuntime): on Kubernetes the empty-per-agent workspace
	// is pod-local or on an NFS export, and cloud runtimes have no
	// broker-disk directory at all.
	rtName := ""
	if rt != nil {
		rtName = rt.Name()
	}
	if !api.IsLocalDiskRuntime(rtName) {
		return "", fmt.Errorf("%w: agent %q: empty-per-agent reincarnation is supported only on local-disk runtimes (docker, podman, container), not %q", ErrReprovisionRefused, agentName, rtName)
	}
	return agentDir, nil
}

func (m *AgentManager) Provision(ctx context.Context, opts api.StartOptions) (*api.ScionConfig, error) {
	if opts.WorkspaceSource == api.WorkspaceSourceMoveBundle && !MoveBundleRuntimeSupported(m.runtimeName()) {
		return nil, fmt.Errorf("move-bundle workspace is not supported on runtime %q", m.runtimeName())
	}
	// A create over a legacy agent directory no agent owns is refused
	// before anything runs. A project dir that does not resolve fails here
	// too (fail closed), as GetAgent would.
	projectDir, err := config.GetResolvedProjectDir(opts.ProjectPath)
	if err != nil {
		return nil, err
	}
	if err := refuseRetiredLegacyAgent(projectDir, opts); err != nil {
		return nil, err
	}
	// A forced move's provision never touches an agent directory it did not
	// create: an existing one (even an empty leftover that GetAgent would
	// clear as stale) refuses the provision before anything runs.
	if opts.MoveReincarnationID != "" {
		agentDir, err := provisionAgentStateDir(ctx, opts)
		if err != nil {
			return nil, fmt.Errorf("%w: resolve the agent directory: %v", ErrMoveWorkspaceUnconfirmed, err)
		}
		if err := checkMovePathAbsent(agentDir); err != nil {
			return nil, err
		}
	}
	ctx = m.withWorkspaceLock(ctx)
	ctx = contextWithAgentRuntime(ctx, m.runtimeName())
	ctx, inlineCfg := buildProvisionContext(ctx, opts)
	agentDir, agentHome, _, cfg, err := GetAgent(ctx, opts.Name, opts.Template, opts.Image, opts.HarnessConfig, opts.ProjectPath, opts.Profile, "created", opts.Branch, opts.Workspace, inlineCfg)
	if err != nil {
		return cfg, err
	}

	// A create: the later start must not mistake this agent for one that
	// predates per-agent NFS directories (see nfsKeepSharedCheckout and
	// cloudRunKeepSharedCheckout). Recorded as soon as GetAgent has made
	// the agent directory, before anything else can fail: a create that
	// fails later and is started afterwards (not as a create) would
	// otherwise be pinned to the shared checkout for good.
	if opts.FreshProvision {
		recordNFSAgentDir(agentDir, opts.Name)
		recordCloudRunAgentWorkspace(agentDir, opts.Name)
	}
	if err := provisionFinish(m, opts, agentDir, agentHome, cfg); err != nil {
		return cfg, err
	}
	if err := m.provisionMoveBundleTarget(ctx, opts, projectDir, agentDir, agentHome); err != nil {
		if opts.MoveReincarnationID != "" {
			_ = removeAgentDirGuarded(projectAgentFilesGuard(ctx, projectDir, opts.Name, agentDir, agentHome), agentDir, "")
		}
		return cfg, err
	}

	// A provision-only create carries no run (the hub mints runs only for
	// starts), yet it may reuse, or newly provision, files under a name an
	// earlier same-named agent's late delete still targets by that agent's
	// run. Record a provision owner so such a delete leaves these files
	// alone (ptone/scion#2675). The agent's own delete names no run until
	// it is started, and its first start records its run in place of this.
	// If a runtime entry for the name still exists in this project (or the
	// runtime cannot be listed), the files stay that entry's run's.
	// The owner is recorded in the host-owned HostStateFile in agentDir
	// (recordRunOwnerInAgentDir); a failure, including a record that would
	// not land in agentDir, is logged and the provision carries on.
	if opts.FreshProvision && opts.RunID == "" && !m.hasRuntimeEntry(ctx, opts) {
		if err := recordRunOwnerInAgentDir(RunOwnerTargetFor(opts), agentDir, ProvisionOwnerPrefix+uuid.NewString()); err != nil {
			slog.Warn("Provision: failed to record the provision owner in the host state file",
				"agent", opts.Name, "error", err)
		}
	}

	// If a task was provided, write it to prompt.md for later execution
	if opts.Task != "" {
		promptFile := filepath.Join(agentDir, "prompt.md")
		if writeErr := os.WriteFile(promptFile, []byte(opts.Task), 0644); writeErr != nil {
			return cfg, fmt.Errorf("failed to write task to prompt.md: %w", writeErr)
		}
	}

	return withProvisionedImage(ctx, opts, agentDir, cfg)
}

// resolveHarnessConfigDir returns the harness-config directory for an agent,
// preferring a Hub-hydrated path recorded on the context (§7.3 step 4) over the
// on-disk FindHarnessConfigDir search. This lets a broker that lacks the
// harness-config locally use the copy fetched from the Hub's storage backend.
// The ordering itself lives in config.ResolveHarnessConfigDir, which the
// runtime broker's preflights share.
func resolveHarnessConfigDir(ctx context.Context, name, projectPath string, templatePaths ...string) (*config.HarnessConfigDir, error) {
	return config.ResolveHarnessConfigDir(api.HarnessConfigPathFromContext(ctx), name, projectPath, templatePaths...)
}

// isGitWorkspaceProject reports whether projectDir should be treated as a
// git project when deciding how to provision or validate its workspace
// source. Inside an agent container (SCION_HOST_UID set), git detection is
// suppressed: container worktrees produce path-identity mismatches, since
// --relative-paths are computed against the container mount layout, not the
// host filesystem. ProvisionAgent (resolving the workspace source on first
// provision) and Start()'s workspaceSourceRoots (validating it on every
// start, including resume) both call this, so a workspace provisioned
// through the non-git branch under SCION_HOST_UID is never re-classified as
// git later and checked against a repo root it was never provisioned
// relative to.
func isGitWorkspaceProject(projectDir string) bool {
	return util.IsGitRepoDir(projectDir) && os.Getenv("SCION_HOST_UID") == ""
}

// isProjectConfigsPath reports whether projectDir is a marker-resolved,
// externalized project directory under the global project-configs tree
// (~/.scion/project-configs/<dir>/.scion, config.ResolveProjectMarker's
// output for a hub-dispatched project whose own directory holds only a
// .scion marker file, not a full .scion directory). Unlike a plain
// externalized project's own .scion directory, filepath.Dir(projectDir)
// here names storage for the project's configuration only, never the
// project's actual files.
func isProjectConfigsPath(projectDir string) bool {
	globalDir, err := config.GetGlobalDir()
	if err != nil {
		return false
	}
	projectConfigsDir := filepath.Join(globalDir, config.ProjectConfigsDir)
	return filepath.Dir(filepath.Dir(projectDir)) == projectConfigsDir
}

// resolvedTemplate is the read-only outcome of resolving an agent's template
// chain and harness-config: no provisioning, clone, file write or runtime
// call. It is the return value of resolveTemplateAndHarnessConfig.
type resolvedTemplate struct {
	// Config is the template chain's merged scion-agent config (template
	// layers plus, when supplied, the inline config), before the
	// harness-config base layer and its Harness/HarnessConfig fields are
	// applied by the caller.
	Config *api.ScionConfig
	// Chain is the resolved template chain, in merge order.
	Chain []*config.Template
	// TemplatePaths is Chain's on-disk paths, in the same order.
	TemplatePaths []string
	// HarnessConfigName is the resolved harness-config name.
	HarnessConfigName string
	// HarnessConfigDir is the loaded harness-config directory.
	HarnessConfigDir *config.HarnessConfigDir
	// TemplateWarnings are the deprecated-field warnings for the template
	// chain's own merged config: no inline config and no harness-config
	// layer, so a value the harness-config supplies is never reported as
	// set by the template.
	TemplateWarnings []string
}

// resolveTemplateAndHarnessConfig resolves templateName's template chain and
// the agent's harness-config, merging template (and, when supplied, inline)
// config along the way. It performs no provisioning, clone, file write or
// runtime call — only template/harness-config lookups and in-memory merges —
// so it is safe to call before an agent directory exists.
//
// ProvisionAgent calls this to build the on-disk config it then writes.
// Manager.Preflight (design t1-async-create-v11.md §3.1 "Admission", §7
// P1b-1) calls it too, so that an async create's ErrTemplateNotFound /
// ErrHarnessConfigNotFound surfaces synchronously during admission, exactly
// as GetAgent/ProvisionAgent would raise it — the two resolutions go through
// this one function and cannot drift apart.
//
// projectPath is the project path as the caller supplied it; the template
// chain is resolved against it. projectDir is config.GetResolvedProjectDir's
// result for it: harness-config resolution uses that single resolved project
// dir for provisioning, launch (Start's harness.Resolve) and the runtime
// broker's policy gate.
func resolveTemplateAndHarnessConfig(ctx context.Context, templateName, harnessConfig, projectPath, projectDir, profileName string, settings *config.VersionedSettings, inlineCfg *api.ScionConfig) (*resolvedTemplate, error) {
	// Shell execution containers take no template (security audit H1 / H1-R):
	// do not resolve or merge a local "default" or named template chain when
	// the request or inline config already selects the reserved "shell"
	// harness config.
	isShellRequested := harnessConfig == config.ShellHarnessConfigName ||
		(inlineCfg != nil && (inlineCfg.HarnessConfig == config.ShellHarnessConfigName || inlineCfg.Harness == config.ShellHarnessConfigName))

	var chain []*config.Template
	if !isShellRequested {
		var err error
		chain, err = templateChainFor(ctx, templateName, projectPath, settings)
		if err != nil {
			return nil, fmt.Errorf("failed to load template: %w", err)
		}
	}

	// Each template contributes its job keys only (ptone/scion#4524):
	// templateJobConfig drops its environment keys (reported) and its env,
	// which is the separate template env layer Start applies as a final
	// fill. Template env is therefore never merged into the agent config or
	// persisted in scion-agent.json.
	finalScionCfg := &api.ScionConfig{}
	for _, tpl := range chain {
		// Load scion-agent config from this template and merge it
		tplCfg, err := tpl.LoadConfig()
		if err != nil {
			return nil, fmt.Errorf("failed to load config from template %s: %w", templateRef(tpl), err)
		}

		// Validate: reject legacy templates that still have a 'harness' field
		if err := config.ValidateAgnosticTemplate(tplCfg); err != nil {
			return nil, fmt.Errorf("template %s: %w", templateRef(tpl), err)
		}

		finalScionCfg = config.MergeScionConfig(finalScionCfg, templateJobConfig(ctx, tpl, tplCfg))
	}
	templateWarnings := config.WarnDeprecatedTemplateFields(finalScionCfg)

	if inlineCfg != nil {
		finalScionCfg = config.MergeScionConfig(finalScionCfg, inlineCfg)
	}

	// Resolve harness-config name (unified resolution chain)
	hcResolution, err := config.ResolveHarnessConfigName(config.HarnessConfigInputs{
		CLIFlag:     harnessConfig,
		TemplateCfg: finalScionCfg,
		Settings:    settings,
		ProfileName: profileName,
	})
	if err != nil {
		return nil, err
	}
	harnessConfigName := hcResolution.Name

	// The broker must never resolve "shell" from a template, settings, or
	// profile default — only when the request explicitly names it
	// (ptone/scion#8812 §3.2, §14).
	if harnessConfigName == config.ShellHarnessConfigName && !isShellRequested {
		msg := fmt.Sprintf("harness-config %q must be requested explicitly and cannot be resolved from %s", config.ShellHarnessConfigName, hcResolution.Source)
		switch hcResolution.Source {
		case "template-default":
			return nil, &config.TemplatePreflightError{Field: "default_harness_config", Message: msg}
		case "template-harness-config":
			return nil, &config.TemplatePreflightError{Field: "harness_config", Message: msg}
		default:
			return nil, errors.New(msg)
		}
	}

	// Load harness-config from disk (check template dirs first)
	var templatePaths []string
	for _, tpl := range chain {
		templatePaths = append(templatePaths, tpl.Path)
	}
	hcDir, err := resolveHarnessConfigDir(ctx, harnessConfigName, projectDir, templatePaths...)
	if err != nil {
		return nil, fmt.Errorf("failed to find harness-config %q: %w", harnessConfigName, err)
	}
	if err := CheckHarnessConfigPolicy(ctx, harnessConfigName, harness.EffectiveConfig(harnessConfigName, hcDir, settings, profileName)); err != nil {
		return nil, err
	}
	// The runtime is not known here; Start checks again with it.
	if err := CheckHostedHarnessConfig(api.IsHostedModeFromContext(ctx), hcDir, ""); err != nil {
		return nil, err
	}

	return &resolvedTemplate{
		Config:            finalScionCfg,
		Chain:             chain,
		TemplatePaths:     templatePaths,
		HarnessConfigName: harnessConfigName,
		HarnessConfigDir:  hcDir,
		TemplateWarnings:  templateWarnings,
	}, nil
}

// Preflight resolves opts' template and harness config through
// resolveTemplateAndHarnessConfig — the same function GetAgent/ProvisionAgent
// use — without provisioning, cloning, writing files or calling the runtime
// (design t1-async-create-v11.md §3.1 "Admission", §7 P1b-1). It surfaces
// config.ErrTemplateNotFound / config.ErrHarnessConfigNotFound synchronously,
// during admission, for an async create: Manager.Start would otherwise raise
// the same errors, but only from inside the launch goroutine.
func (m *AgentManager) Preflight(ctx context.Context, opts api.StartOptions) error {
	rt, projectDir, profileName, settings, err := preflightResolveDetails(ctx, opts)
	if err != nil {
		return err
	}
	// If the agent already has persisted state on disk (scion-agent.json /
	// prompt.md), defer command validation to Start, which loads those files.
	if agentDir, _, dirErr := AgentStateDir(projectDir, opts.Name, opts.SharedWorkspace, opts.HubProjectID, opts.BrokerMode || opts.HubProjectID != ""); dirErr == nil && agentDir != "" {
		if _, statErr := os.Stat(filepath.Join(agentDir, "scion-agent.json")); statErr == nil {
			return nil
		}
	}
	entry := harness.EffectiveConfig(rt.HarnessConfigName, rt.HarnessConfigDir, settings, profileName)
	noAuth := opts.NoAuth || isNoAuthSelection(opts.HarnessAuth, rt.Config)
	if noAuthModeActive(noAuth, entry.NoAuthConfig) {
		return nil
	}
	var hcSource config.HarnessConfigSource
	if rt.HarnessConfigDir != nil {
		hcSource = rt.HarnessConfigDir.Source
	}
	var entryArgs []string
	if harness.HonoursSettingsArgs(entry.Harness) {
		entryArgs = entry.Args
	}
	runTask, baseCmdArgs := resolveBaseCommandInputs(rt.Config, entryArgs, opts.Task)
	return harness.ValidateEntryCommand(hcSource, entry, runTask, harnessResume(opts), baseCmdArgs)
}

// PreflightResolve is Preflight's resolution as a package function: it
// resolves opts' template chain and harness-config exactly as
// ProvisionAgent does (resolveTemplateAndHarnessConfig), evaluating any
// harness-config policy on ctx, and has no side effects. The runtime broker
// calls it during create admission, before any workspace step, so a policy
// refusal happens before a worktree, agent directory, staged bundle or
// container exists.
func PreflightResolve(ctx context.Context, opts api.StartOptions) error {
	_, _, _, _, err := preflightResolveDetails(ctx, opts)
	return err
}

func preflightResolveDetails(ctx context.Context, opts api.StartOptions) (*resolvedTemplate, string, string, *config.VersionedSettings, error) {
	ctx, inlineCfg := buildProvisionContext(ctx, opts)

	projectDir, err := config.GetResolvedProjectDir(opts.ProjectPath)
	if err != nil {
		return nil, "", "", nil, err
	}

	settings, warnings, _ := config.LoadEffectiveSettingsFor(ctx, projectDir)
	config.PrintDeprecationWarnings(warnings)

	profileName := opts.Profile
	if profileName == "" && settings != nil {
		profileName = settings.ActiveProfile
	}

	templateName := opts.Template
	if templateName == "" {
		defaultTemplate := "default"
		if settings != nil && settings.DefaultTemplate != "" {
			defaultTemplate = settings.DefaultTemplate
		}
		templateName = defaultTemplate
	}

	// The real provisioning repeats this resolution and reports any ignored
	// template environment keys; stay quiet here so each is reported once.
	rt, err := resolveTemplateAndHarnessConfig(withQuietTemplateEnvWarnings(ctx), templateName, opts.HarnessConfig, opts.ProjectPath, projectDir, profileName, settings, inlineCfg)
	return rt, projectDir, profileName, settings, err
}

// templateChainFor resolves the template chain for name. A name equal to the
// operator's settings default_template is an operator value and may be a
// remote source (config.GetOperatorTemplateChainInProject); any other name
// (from a request or an agent's records) resolves through
// config.GetTemplateChainInProject, which never fetches a remote source and
// accepts an absolute directory only from the broker's own template cache.
func templateChainFor(ctx context.Context, name, projectPath string, settings *config.VersionedSettings) ([]*config.Template, error) {
	if settings != nil && settings.DefaultTemplate != "" && name == settings.DefaultTemplate {
		return config.GetOperatorTemplateChainInProject(ctx, name, projectPath)
	}
	return config.GetTemplateChainInProject(ctx, name, projectPath)
}

// plainProjectWorkspaceSource is the directory a plain non-git project's
// agents mount as their workspace (ProvisionAgent's Case 3 fallback): the
// directory that holds the project directory. DeleteAgentFiles protects it
// from removal through the same function.
func plainProjectWorkspaceSource(projectDir string) string {
	return filepath.Dir(projectDir)
}

// checkedPlainProjectWorkspaceSource is plainProjectWorkspaceSource for
// provisioning: it refuses a projectDir that is not a .scion directory, so a
// plain workspace is never the parent of a bare directory. The delete guard
// keeps the unchecked form, where protecting the parent is the safe side.
func checkedPlainProjectWorkspaceSource(projectDir string) (string, error) {
	if filepath.Base(projectDir) != config.DotScion {
		return "", ErrProjectPathNotInitialized
	}
	return plainProjectWorkspaceSource(projectDir), nil
}

// resolveProjectRoot determines the project root directory on this broker.
// Used for resolving relative --workspace paths against the project's logical root.
func resolveProjectRoot(settings *config.VersionedSettings, projectDir string) string {
	if settings != nil && settings.WorkspacePath != "" {
		return settings.WorkspacePath
	}
	if filepath.Base(projectDir) == config.DotScion {
		return filepath.Dir(projectDir)
	}
	return projectDir
}

// resolveWorkspaceSubdir resolves a relative workspace subdirectory path
// against a project root, with containment checks to prevent directory
// traversal and symlink escapes.
func resolveWorkspaceSubdir(projectRoot, subdir string) (string, error) {
	if filepath.IsAbs(subdir) {
		return "", fmt.Errorf("workspace subdir must be relative, got absolute path: %s", subdir)
	}

	cleaned := filepath.Clean(subdir)
	if cleaned == "." {
		return projectRoot, nil
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("workspace subdir %q escapes project root (contains '..')", subdir)
	}

	joined := filepath.Join(projectRoot, cleaned)

	if _, err := os.Stat(joined); os.IsNotExist(err) {
		return "", fmt.Errorf("workspace subdirectory does not exist: %s", joined)
	}

	realRoot, err := filepath.EvalSymlinks(projectRoot)
	if err != nil {
		return "", fmt.Errorf("failed to resolve project root: %w", err)
	}
	realJoined, err := filepath.EvalSymlinks(joined)
	if err != nil {
		return "", fmt.Errorf("failed to resolve workspace subdir: %w", err)
	}

	rel, err := filepath.Rel(realRoot, realJoined)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("workspace subdir %q resolves to %s which is outside project root %s", subdir, realJoined, realRoot)
	}

	return realJoined, nil
}

// checkAgentDirContained computes the on-disk directory for agentName under
// projectDir exactly as config.GetAgentDir does, and confirms the result is
// still a direct child of the same root config.SelectAgentsRoot selected --
// the external agents dir when sharedWorkspace is true and one is
// configured, else <projectDir>/agents (GetAgentDir is defined in terms of
// SelectAgentsRoot, so the two roots can never drift apart).
//
// Both ProvisionAgent and GetAgent call this immediately after resolving
// agentName into a directory, before either one creates, removes, or
// otherwise acts on it: ProvisionAgent's git-clone and worktree branches
// clear an existing workspace under agentDir, and GetAgent's stale-
// directory branch removes agentDir outright. agentName is expected to be a
// single path element by the time it reaches either function (see
// runtimebroker's isSingleCleanPathElement, the other half of this
// defense-in-depth pair), but neither caller is guaranteed to have gone
// through that check -- Reprovision calls ProvisionAgent directly, not
// through GetAgent -- so this fails closed on its own rather than trust the
// caller.
func checkAgentDirContained(projectDir, agentName string, sharedWorkspace bool) (string, error) {
	dir, _, err := agentStateDir(projectDir, agentName, sharedWorkspace, "", false)
	return dir, err
}

// agentStateDir is the single resolution of an agent's broker-side state
// directory (scion-agent.json, prompt.md, the harness inputs and secrets
// records, image provenance) for GetAgent and ProvisionAgent. Agent state for
// shared-workspace projects is always resolved from the broker-side agent
// dir:
//   - the external agents root comes from config.AgentDirForProject, from the
//     hub-supplied project ID when there is one (never from the project-id
//     marker inside the project, which a shared workspace exposes to
//     containers);
//   - an agent whose external directory holds scion-agent.json is a
//     shared-workspace agent whatever sharedWorkspace says (in worktree mode
//     only home/ is external, never scion-agent.json), so its in-project
//     <project>/agents/<name>, which a shared workspace mount exposes to
//     containers, is never used (except when the external root is the
//     project's own agents root, as in a hub-native project; see
//     effectiveSharedWorkspace);
//   - with strict set (broker mode, or a hub-supplied project ID), a
//     shared-workspace agent whose external root cannot be determined is an
//     error (config.ErrAgentStateDirUnavailable), never the in-project root.
//     Without strict (a local CLI start of a project with no project ID and
//     no hub), there is no external root at all and the in-project root is
//     used, as for any local project.
//
// The returned shared flag is the effective one. The choice depends only on
// broker-side state and the caller's inputs, and is made before anything is
// read from the agent directory.
func agentStateDir(projectDir, agentName string, sharedWorkspace bool, hubProjectID string, strict bool) (string, bool, error) {
	shared := effectiveSharedWorkspace(projectDir, agentName, sharedWorkspace, hubProjectID)
	dir, err := config.AgentDirForProject(projectDir, agentName, shared, hubProjectID)
	if err != nil && shared && !strict && hubProjectID == "" && errors.Is(err, config.ErrAgentStateDirUnavailable) {
		dir, err = config.AgentDirForProject(projectDir, agentName, false, "")
	}
	if err != nil {
		return "", shared, err
	}
	return dir, shared, nil
}

// effectiveSharedWorkspace reports whether agentName's state lives in the
// broker-side (external) agents directory: sharedWorkspace, or an external
// agent directory (located from hubProjectID when set) holding a regular
// scion-agent.json.
//
// When the external agents root is the project's own agents root (a
// hub-native project, whose resolved project dir is the external
// project-config dir), an existing scion-agent.json there says nothing about
// the workspace mode, so only sharedWorkspace counts.
func effectiveSharedWorkspace(projectDir, agentName string, sharedWorkspace bool, hubProjectID string) bool {
	if sharedWorkspace {
		return true
	}
	// A shared project configuration keeps every agent's state in the
	// external root (config.AgentsRootForProject), so its presence there
	// says nothing about the workspace mode.
	if config.IsSharedProjectConfigDir(projectDir) {
		return false
	}
	ext, err := config.AgentDirForProject(projectDir, agentName, true, hubProjectID)
	if err != nil {
		return false
	}
	if sameDir(filepath.Dir(ext), filepath.Join(projectDir, "agents")) {
		return false
	}
	info, err := os.Stat(filepath.Join(ext, "scion-agent.json"))
	return err == nil && info.Mode().IsRegular()
}

// sameDir reports whether a and b name the same directory: equal cleaned
// paths, or both exist and are the same file (e.g. via a symlink).
func sameDir(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	ai, err := os.Stat(a)
	if err != nil {
		return false
	}
	bi, err := os.Stat(b)
	if err != nil {
		return false
	}
	return os.SameFile(ai, bi)
}

// withAgentStateDir resolves agentName's state directory with agentStateDir
// from ctx's shared-workspace flag and hub project ID, and returns ctx with
// the effective shared-workspace flag.
func withAgentStateDir(ctx context.Context, projectDir, agentName string) (context.Context, string, bool, error) {
	requested := api.IsSharedWorkspaceFromContext(ctx)
	hubProjectID := api.HubProjectIDFromContext(ctx)
	strict := api.IsBrokerModeFromContext(ctx) || hubProjectID != ""
	dir, shared, err := agentStateDir(projectDir, agentName, requested, hubProjectID, strict)
	if shared && !requested {
		ctx = api.ContextWithSharedWorkspace(ctx)
	}
	return ctx, dir, shared, err
}

// AgentNeedsProvision reports whether starting the agent opts names would
// provision it again rather than load its existing state: GetAgent
// provisions when the agent's state directory does not exist, or exists
// without a scion-agent.json (a stale directory it removes first). The state
// directory is resolved the way Start resolves it, from the same options
// (broker mode, shared workspace, Hub project ID). It reads the filesystem
// only and changes nothing.
func AgentNeedsProvision(ctx context.Context, opts api.StartOptions) (bool, error) {
	agentDir, err := provisionAgentStateDir(ctx, opts)
	if err != nil {
		return false, err
	}
	return !agentStateProvisioned(agentDir), nil
}

// provisionAgentStateDir resolves the broker-side state directory of the
// agent opts names exactly as Provision and Start resolve it: from the
// resolved project dir and the provisioning context (broker mode, shared
// workspace, Hub project ID). It reads the filesystem only and changes
// nothing. AgentNeedsProvision and CheckMoveWorkspaceAbsent share it, so
// neither computes the directory a second way.
func provisionAgentStateDir(ctx context.Context, opts api.StartOptions) (string, error) {
	projectDir, err := config.GetResolvedProjectDir(opts.ProjectPath)
	if err != nil {
		return "", err
	}
	ctx, _ = buildProvisionContext(ctx, opts)
	_, agentDir, _, err := withAgentStateDir(ctx, projectDir, opts.Name)
	return agentDir, err
}

// agentStateProvisioned reports whether agentDir holds a provisioned agent:
// the directory exists and has a scion-agent config entry. A directory that cannot be
// read counts as provisioned, so a caller does not treat an unreadable agent
// as one to provision again.
func agentStateProvisioned(agentDir string) bool {
	if _, err := os.Stat(agentDir); err != nil {
		return !os.IsNotExist(err)
	}
	// A config entry that is refused (a link, a hard link, not a regular
	// file) counts as provisioned, so it is never provisioned over; the start
	// then fails on the refused read.
	return config.AgentConfigEntryExists(agentDir)
}

// CheckAgentDirContained is the exported form of checkAgentDirContained, for
// callers outside this package that resolve an agent directory from a
// request-supplied name and need to verify containment before their own file
// operations -- e.g. runtimebroker's deleteAgent and startAgent handlers,
// which run this alongside their own isSingleCleanPathElement check at the
// request boundary, the same defense-in-depth pairing ProvisionAgent and
// GetAgent already use within this package.
func CheckAgentDirContained(projectDir, agentName string, sharedWorkspace bool) (string, error) {
	return checkAgentDirContained(projectDir, agentName, sharedWorkspace)
}

func ProvisionAgent(ctx context.Context, agentName string, templateName string, agentImage string, harnessConfig string, projectPath string, profileName string, optionalStatus string, branch string, workspace string, inlineConfig ...*api.ScionConfig) (_ string, _ string, _ *api.ScionConfig, retErr error) {
	provisionStart := time.Now()
	// 1. Prepare agent directories
	moveBundle := api.WorkspaceSourceFromContext(ctx) == api.WorkspaceSourceMoveBundle
	ownWorkspace := api.GitCloneFromContext(ctx) != nil || api.IsEmptyPerAgentWorkspaceFromContext(ctx) || api.IsSharedWorkspaceFromContext(ctx) || moveBundle
	projectDir, err := resolveExplicitProjectDir(projectPath, workspace, ownWorkspace)
	if err != nil {
		return "", "", nil, err
	}
	// A plain project's explicit path must hold its .scion entry, checked
	// before anything is written under it (checkExplicitProjectPath).
	if err := checkExplicitProjectPath(projectPath, projectDir, workspace, ownWorkspace); err != nil {
		return "", "", nil, err
	}
	if api.IsHostedModeFromContext(ctx) && workspace != "" && filepath.IsAbs(workspace) {
		if err := validateHostedAbsoluteWorkspace(ctx, projectPath, projectDir, workspace); err != nil {
			return "", "", nil, err
		}
	}

	settings, warnings, _ := config.LoadEffectiveSettingsFor(ctx, projectDir)
	config.PrintDeprecationWarnings(warnings)
	if profileName == "" && settings != nil {
		profileName = settings.ActiveProfile
	}
	if pins, err := dockerCheckProfile(ctx, settings, profileName); err != nil {
		return "", "", nil, err
	} else if pins != nil {
		return "", "", nil, errDockerCheckProfile
	}

	projectName := config.GetProjectName(projectDir)
	isGitWorkspace := util.IsGitRepoDir(projectDir) // preserve for skill configuration before container override
	isGit := isGitWorkspaceProject(projectDir)

	// Verify .gitignore if in a repo
	if isGit {
		// Find the projectDir relative to repo root if possible
		root, err := util.RepoRootDir(projectDir)
		if err == nil {
			rel, err := filepath.Rel(root, projectDir)
			if err == nil && !strings.HasPrefix(rel, "..") {
				agentsPath := filepath.Join(rel, "agents")
				if !util.IsIgnored(root, agentsPath+"/") {
					return "", "", nil, fmt.Errorf("security error: '%s/' must be in .gitignore when using a project-local project", agentsPath)
				}
				// Note: .scion/agents/ is the security-critical path (checked above).
				// .scion/ itself is intentionally NOT fully gitignored so that
				// templates/ and other config can be committed.
			}
		}
	}
	ctx, agentDir, sharedWorkspace, err := withAgentStateDir(ctx, projectDir, agentName)
	if err != nil {
		return "", "", nil, err
	}
	emptyPerAgent := api.IsEmptyPerAgentWorkspaceFromContext(ctx)
	if emptyPerAgent {
		// Empty-per-agent (design #2703) always means the private
		// agents/<slug>/workspace directory below; a request that also names
		// another workspace source is contradictory, so refuse it rather than
		// guess which one wins.
		switch {
		case workspace != "":
			return "", "", nil, fmt.Errorf("empty-per-agent workspace does not take a workspace path (got %q)", workspace)
		case sharedWorkspace:
			return "", "", nil, fmt.Errorf("empty-per-agent workspace cannot be combined with a shared workspace")
		case api.GitCloneFromContext(ctx) != nil:
			return "", "", nil, fmt.Errorf("empty-per-agent workspace cannot be combined with a git clone")
		}
	}

	// An agent-scoped workspace (empty-per-agent, or clone-per-agent: a git
	// clone in the clone-per-agent mode, isClonePerAgentWorkspace; never a
	// worktree-per-agent dispatch's clone) of a project on a shared Layout
	// is the agent's directory on the
	// share, never below the broker-local agentDir
	// (sharedLayoutAgentWorkspace). Start's NFS leaf helpers create that
	// directory with the share's modes, so provisioning neither creates nor
	// clears it.
	var sharedAgentWorkspace string
	if !sharedWorkspace && (emptyPerAgent || isClonePerAgentWorkspace(ctx) || moveBundle) {
		sharedAgentWorkspace, err = sharedLayoutAgentWorkspace(ctx, settings, projectDir, agentName, agentDir)
		if err != nil {
			return "", "", nil, err
		}
	}

	agentHome := config.GetAgentHomePath(projectDir, agentName)
	// filesGuard is the agent files guard for every removal below, built on
	// first use (projectAgentFilesGuard).
	var filesGuardMemo *agentFilesGuard
	filesGuard := func() *agentFilesGuard {
		if filesGuardMemo == nil {
			filesGuardMemo = projectAgentFilesGuard(ctx, projectDir, agentName, agentDir, agentHome)
		}
		return filesGuardMemo
	}
	// In worktree mode the workspace lives under agentDir so git's relative
	// worktree pointers resolve correctly. In shared-workspace mode there is
	// no per-agent workspace dir — the project-wide checkout is mounted directly.
	var agentWorkspace string
	if !sharedWorkspace {
		agentWorkspace = filepath.Join(agentDir, "workspace")
		if sharedAgentWorkspace != "" {
			agentWorkspace = sharedAgentWorkspace
		}
	}

	// Migrate any pre-existing in-project state for shared-workspace agents to
	// the external location so siblings stop seeing it via /workspace. This
	// covers agents provisioned before the shared-workspace isolation change.
	if sharedWorkspace {
		legacyDir := filepath.Join(projectDir, "agents", agentName)
		if legacyDir != agentDir {
			migrateLegacyAgentState(legacyDir, agentDir)
		}
	}

	// A reincarnation reprovision of an empty-per-agent agent reuses the
	// private workspace in place and never creates it (miller79/scion#167).
	// Manager.Reprovision already checked it, but it is checked again here,
	// before anything is written, so a workspace removed in between is
	// refused rather than recreated empty by the MkdirAll below.
	reprovision := api.IsReprovisionFromContext(ctx)
	if emptyPerAgent && reprovision {
		if info, statErr := os.Lstat(agentWorkspace); statErr != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", "", nil, fmt.Errorf("%w: agent %q workspace at %s is gone or no longer a real directory at provision time; reincarnate never recreates it", ErrReprovisionRefused, agentName, agentWorkspace)
		}
	}

	// 2a-inline. Capture the inline config (if provided) for the merge below.
	var inlineCfg *api.ScionConfig
	if len(inlineConfig) > 0 && inlineConfig[0] != nil {
		inlineCfg = inlineConfig[0]
	}

	// Capture the inline config's own image/pull-policy — if any — before
	// harness-config resolution. Deliberately NOT finalScionCfg.Image: that
	// already includes the template's contribution, and a template is
	// re-read live on every Start (see run.go), so persisting it here would
	// let a create-time template snapshot outrank the CURRENT template on a
	// later restart. Only the inline config has no live source to re-derive
	// from at Start time — a local restart's request has no --config unless
	// the caller repeats it — so only its contribution needs to survive via
	// agent-info.json (AgentInfo.ExplicitImage / .ExplicitImagePullPolicy),
	// as the explicit tier's fallback when the current Start request has no
	// inline image/pull-policy of its own (ptone/scion#2156).
	explicitImage := ""
	explicitPullPolicy := ""
	if inlineCfg != nil {
		explicitImage = inlineCfg.Image
		if inlineCfg.Kubernetes != nil {
			explicitPullPolicy = inlineCfg.Kubernetes.ImagePullPolicy
		}
	}

	// 2, 2b, 2c. Load the template chain, merge configs and resolve the
	// harness-config, through the same resolution Preflight uses. This runs
	// before the agent directory and workspace are created, so a resolution
	// failure (unknown template or harness-config) leaves nothing behind:
	// no agent dir, no worktree and no branch (ptone/scion#3135).
	rt, err := resolveTemplateAndHarnessConfig(ctx, templateName, harnessConfig, projectPath, projectDir, profileName, settings, inlineCfg)
	if err != nil {
		return "", "", nil, err
	}
	logTemplateUnlimitedCounts(ctx, rt.Chain)
	// Claim the agent dir and home by creating them: os.Mkdir succeeds only
	// for the caller that actually creates the directory, so of two
	// concurrent first provisions only one treats it as its own, and a
	// directory that already existed is never treated as created here.
	if err := ensureAgentStateDir(filepath.Dir(agentDir)); err != nil {
		return "", "", nil, fmt.Errorf("failed to create agent directory: %w", err)
	}
	newAgentDir, err := claimDir(agentDir)
	if err != nil {
		return "", "", nil, fmt.Errorf("failed to create agent directory: %w", err)
	}
	// A forced move never provisions into an agent directory it did not
	// create.
	moveID := moveReincarnationIDFrom(ctx)
	if moveID != "" && !newAgentDir {
		return "", "", nil, fmt.Errorf("%w: the agent directory already exists", ErrMoveWorkspacePresent)
	}
	newAgentHome := false
	newAgentHomeParent := false
	// Track a sharer entry added by this provision call so a later failure
	// releases it (ptone/scion#6901). Registered before the newAgentDir
	// cleanup defer so LIFO execution removes a newly created worktree before
	// unregistering its sharer entry; on the attach path, only this agent's
	// entry is removed while pre-existing sharers and their worktree stay
	// untouched.
	var (
		registeredSharerRoot   string
		registeredSharerBranch string
		registeredSharerKey    string
	)
	defer func() {
		if retErr == nil || registeredSharerBranch == "" {
			return
		}
		if err := provision.WithSharerLock(context.Background(), registeredSharerRoot, false, false, func(context.Context) error {
			_, _, err := provision.UnregisterSharer(registeredSharerRoot, projectDir, registeredSharerBranch, registeredSharerKey)
			return err
		}); err != nil {
			slog.Warn("provision: failed to unregister sharer during failure cleanup",
				"agent", registeredSharerKey, "branch", registeredSharerBranch, "error", err)
		}
	}()
	if newAgentDir {
		// A failed first provision removes what this call created, so the
		// next start provisions the agent afresh. Without this, the copied
		// home would be left with no scion-agent.json, which GetAgent keeps
		// and refuses rather than removes (ptone/scion#4438). A directory
		// that existed before this call is never removed here.
		defer func() {
			if retErr == nil {
				return
			}
			slog.Warn("provision: failed before completing; removing the agent directory it created",
				"agent", agentName, "agent_dir", agentDir, "error", retErr)
			// A refusal is logged by the guard; nothing is removed then.
			// An agent-scoped workspace on a shared Layout is outside
			// agentDir and no worktree, so it names no worktree entry.
			worktreeEntry := agentWorkspace
			if sharedAgentWorkspace != "" {
				worktreeEntry = ""
			}
			_ = removeAgentDirGuarded(filesGuard(), agentDir, worktreeEntry)
			if newAgentHome && !pathWithin(agentHome, agentDir) {
				_ = removeAgentDirGuarded(filesGuard(), agentHome, "")
			}
			// The home's parent this call claimed, whether or not the home
			// itself was claimed (the home claim can fail after it).
			if homeParent := filepath.Dir(agentHome); newAgentHomeParent && !pathWithin(homeParent, agentDir) {
				if moveID != "" {
					// The move marker this call wrote there.
					_ = os.Remove(filepath.Join(homeParent, MoveMarkerFile))
				}
				// os.Remove only removes an empty directory.
				_ = os.Remove(homeParent)
			}
		}()
	}
	// A forced move's provision marks the agent directory it created as
	// the move's before anything else is written there (a failed write
	// fails the provision, and the deferred cleanup above removes the
	// directory); a rollback delete removes only directories marked with
	// the move's reincarnation ID (CheckMoveMarkers).
	if moveID != "" {
		if err := writeMoveMarker(agentDir, moveID); err != nil {
			return "", "", nil, fmt.Errorf("failed to write the move marker: %w", err)
		}
	}
	if err := ensureAgentStateDir(agentDir); err != nil {
		return "", "", nil, fmt.Errorf("failed to create agent directory: %w", err)
	}
	if newAgentDir {
		// A new agent chooses its home storage at its first start; see
		// resolveHomeStorage.
		if err := markHomeStoragePending(agentDir); err != nil {
			return "", "", nil, fmt.Errorf("failed to record the agent's home storage: %w", err)
		}
	}
	homeParent := filepath.Dir(agentHome)
	if err := ensureAgentStateDir(filepath.Dir(homeParent)); err != nil {
		return "", "", nil, fmt.Errorf("failed to create agent home: %w", err)
	}
	if newAgentHomeParent, err = claimDir(homeParent); err != nil {
		return "", "", nil, fmt.Errorf("failed to create agent home: %w", err)
	}
	// In a split-storage layout the home's parent (the external agents
	// root's <name>) is another agent directory a forced move creates, and
	// one its rollback delete removes: mark it as the move's too, right
	// after claiming it.
	if moveID != "" && newAgentHomeParent {
		if err := writeMoveMarker(homeParent, moveID); err != nil {
			_ = os.Remove(filepath.Join(homeParent, MoveMarkerFile))
			_ = os.Remove(homeParent)
			return "", "", nil, fmt.Errorf("failed to write the move marker: %w", err)
		}
	}
	if newAgentHome, err = claimAgentHome(agentHome); err != nil {
		return "", "", nil, fmt.Errorf("failed to create agent home: %w", err)
	}
	if err := os.MkdirAll(agentHome, 0755); err != nil {
		return "", "", nil, fmt.Errorf("failed to create agent home: %w", err)
	}

	// Create empty prompt.md in agent root
	promptFile := filepath.Join(agentDir, "prompt.md")
	if _, err := os.Stat(promptFile); os.IsNotExist(err) {
		if err := os.WriteFile(promptFile, []byte(""), 0644); err != nil {
			return "", "", nil, fmt.Errorf("failed to create prompt.md: %w", err)
		}
	}

	var workspaceSource string
	explicitWorkspace := false
	// projectRepoRoot is the repository root recorded for a git project
	// (Case 2), "" otherwise.
	var projectRepoRoot string

	// Check for git clone mode from context
	gitClone := api.GitCloneFromContext(ctx)

	// Reject relative workspace for git-clone projects early, before the
	// workspace resolution logic where gitClone takes priority.
	if gitClone != nil && workspace != "" && !filepath.IsAbs(workspace) {
		return "", "", nil, fmt.Errorf("relative --workspace is not supported for git-clone projects; use an absolute path or remove --workspace")
	}

	// Workspace Resolution Logic
	if moveBundle {
		// Bundle move target provision (design §3.5 step 7): create an empty
		// workspace directory (no clone, no worktree, no empty-repo init) so
		// move-bundle/import can populate it before the container starts.
		if rtName := agentRuntimeFromContext(ctx); !MoveBundleRuntimeSupported(rtName) {
			return "", "", nil, fmt.Errorf("move-bundle workspace is not supported on runtime %q", rtName)
		}
		if workspace != "" {
			return "", "", nil, fmt.Errorf("move-bundle workspace does not take a workspace path (got %q)", workspace)
		}
		if sharedWorkspace {
			return "", "", nil, fmt.Errorf("move-bundle workspace cannot be combined with a shared workspace")
		}
		if sharedAgentWorkspace != "" && !isKubernetesRuntime(agentRuntimeFromContext(ctx)) {
			return "", "", nil, fmt.Errorf("move-bundle workspace is not supported on a shared project storage layout")
		}
		if sharedAgentWorkspace == "" {
			if err := os.MkdirAll(agentWorkspace, 0755); err != nil {
				return "", "", nil, fmt.Errorf("failed to create workspace directory: %w", err)
			}
		}
	} else if emptyPerAgent {
		// Empty-per-agent (design #2703): a private, initially empty, non-git
		// directory at <projectDir>/agents/<slug>/workspace. Checked first so
		// that neither settings.WorkspacePath, the global-project directory,
		// a surrounding git repository nor the filepath.Dir(projectDir)
		// fallback of Case 3 can hand the agent a shared directory. Existing
		// content is kept: a restart must not wipe the agent's work. A
		// reprovision never creates it; its existence was checked above.
		if !reprovision && sharedAgentWorkspace == "" {
			if err := os.MkdirAll(agentWorkspace, 0755); err != nil {
				return "", "", nil, fmt.Errorf("failed to create workspace directory: %w", err)
			}
		}
	} else if gitClone != nil {
		// On a shared Layout the workspace is the agent's directory on the
		// share, which Start's NFS leaf helpers create and the provisioning
		// init container clones into: nothing is created or cleared here.
		if sharedAgentWorkspace == "" {
			// Git clone mode: ensure the workspace directory exists and is ready
			// for sciontool to clone into at container startup.
			//
			// If the directory already exists with a real git clone (.git as a
			// directory), preserve it — this is a stopped agent being restarted
			// and sciontool will skip the clone correctly.
			//
			// If the directory has a .git FILE (worktree pointer from a previous
			// local-mode run) or other non-clone content, clear it so sciontool
			// sees an empty workspace and performs a fresh clone.
			if info, err := os.Stat(agentWorkspace); err == nil && info.IsDir() {
				gitDir := filepath.Join(agentWorkspace, ".git")
				gitDirInfo, gitErr := os.Stat(gitDir)
				isRealClone := gitErr == nil && gitDirInfo.IsDir()
				if !isRealClone {
					util.Debugf("provision: clearing stale workspace before git clone: %s", agentWorkspace)
					if err := filesGuard().removeAll(agentWorkspace); err != nil {
						return "", "", nil, fmt.Errorf("failed to clear stale workspace dir: %w", err)
					}
				}
			}
			if err := os.MkdirAll(agentWorkspace, 0755); err != nil {
				return "", "", nil, fmt.Errorf("failed to create workspace dir: %w", err)
			}
		}
	} else if workspace != "" {
		// Case 1: Explicit Workspace provided
		// This overrides everything else. We mount this path directly.
		if filepath.IsAbs(workspace) {
			// Current behavior: mount this exact host path
			absWorkspace, err := filepath.Abs(workspace)
			if err != nil {
				return "", "", nil, fmt.Errorf("failed to resolve absolute path for workspace %s: %w", workspace, err)
			}
			if _, err := os.Stat(absWorkspace); os.IsNotExist(err) {
				return "", "", nil, fmt.Errorf("workspace path does not exist: %s", absWorkspace)
			}
			if err := refuseWorkspaceInAgentsDir(projectDir, absWorkspace); err != nil {
				return "", "", nil, err
			}
			workspaceSource = absWorkspace
			agentWorkspace = ""
			explicitWorkspace = true
		} else {
			// NEW: resolve relative subdir against project root
			// (gitClone + relative workspace is rejected above)
			projectRoot := resolveProjectRoot(settings, projectDir)
			resolved, err := resolveWorkspaceSubdir(projectRoot, workspace)
			if err != nil {
				return "", "", nil, err
			}
			if err := refuseWorkspaceInAgentsDir(projectDir, resolved); err != nil {
				return "", "", nil, err
			}
			workspaceSource = resolved
			agentWorkspace = ""
			explicitWorkspace = true
		}

	} else if isGit {
		// Case 2: Git Repository (and no explicit workspace)
		// The repository root is identified without git
		// (trustedProjectRepoRoot) and must match what git reports;
		// provisioning stops otherwise. It is recorded below.
		trustedRoot, rootErr := checkProvisionRepoRoot(projectDir)
		if rootErr != nil {
			return "", "", nil, rootErr
		}
		projectRepoRoot = trustedRoot
		// A flat Runtime Broker instance serializes the repository's
		// worktree and sharer changes with every instance of its host (the
		// host's workspace lock), through the rest of provisioning.
		var gitRepoRoot string
		if repoRoot, rootErr := util.RepoRootDir(projectDir); rootErr == nil && repoRoot != "" {
			gitRepoRoot = repoRoot
			unlockRepo, lockErr := lockWorkspace(ctx, repoRoot)
			if lockErr != nil {
				return "", "", nil, fmt.Errorf("workspace lock: %w", lockErr)
			}
			defer unlockRepo()
		}
		targetBranch := branch
		if targetBranch == "" {
			// Use slugified agent name for valid git branch names
			targetBranch = api.Slugify(agentName)
		}

		// Serialize worktree attach/create and sharer registration with
		// concurrent deleteAgentFiles teardown on the same repository
		// (ptone/scion#5591).
		//
		// ProvisionAgent registers sharer entries keyed by agentName (unlike
		// ProvisionShared, which keys shared-base entries by hub agent ID;
		// see provision.RegisterSharer for the name-keyed scoping behavior
		// and ptone/scion#6901).
		registerSharer := func(root, branchName, wtPath, key string) error {
			existing, _, listErr := provision.ListSharers(root, projectDir, branchName)
			alreadyPresent := listErr == nil && slices.Contains(existing, key)
			if err := provision.RegisterSharer(root, projectDir, branchName, wtPath, key); err != nil {
				return err
			}
			if !alreadyPresent {
				registeredSharerRoot = root
				registeredSharerBranch = branchName
				registeredSharerKey = key
			}
			return nil
		}
		runGitWorktree := func(ctx context.Context) error {
			// Check if we should use an existing worktree. The branch and
			// worktree lookups run against the project's repository, not the
			// process's current directory: a runtime broker runs outside the
			// repository, and a CWD-relative lookup there misses the agent's
			// existing branch (ptone/scion#4439). That matters most when a
			// worktree-per-agent agent is resumed after its project switched to
			// a shared workspace: agentWorkspace is empty in shared mode, so the
			// agent's existing worktree is the only workspace it can reuse.
			//
			// Only attach to a worktree that is still in place: its directory
			// and its .git entry exist. A registration that fails this is not
			// pruned here: it may be another agent's worktree that this process
			// cannot see. The create path below removes the entry at this
			// agent's own workspace path, and git refuses to check the branch
			// out while any other worktree still holds it (ptone/scion#5071).
			usedExistingWorktree := false
			if gitRepoRoot != "" && util.BranchExistsIn(gitRepoRoot, targetBranch) {
				if existingPath, err := util.FindWorktreeByBranchIn(gitRepoRoot, targetBranch); err == nil && existingPath != "" && worktreeInPlace(existingPath) {
					workspaceSource = existingPath
					agentWorkspace = "" // Using external worktree
					usedExistingWorktree = true
					fmt.Printf("Warning: Relying on existing worktree for branch '%s' at '%s'\n", targetBranch, existingPath)
					// Register as sharer for refcounted teardown (I3). Fail loudly:
					// an untracked agent breaks the refcount (premature/leaked removal).
					if regErr := registerSharer(gitRepoRoot, targetBranch, existingPath, agentName); regErr != nil {
						return fmt.Errorf("register sharer (attach): %w", regErr)
					}
					// Record, broker-side, that this worktree is the agent's own
					// checkout (see isAgentOwnWorkspace), but only for a linked
					// worktree that is neither the main checkout nor holds the
					// project: the main checkout (e.g. --branch naming the
					// branch the user has checked out) holds the project
					// configuration the broker reads, so the agent is attached
					// without the record and gets that .scion read-only.
					if validAttachedWorktree(projectDir, resolvedClean(existingPath)) {
						if err := writeAgentOwnWorkspace(agentDir, existingPath); err != nil {
							return fmt.Errorf("record the attached worktree: %w", err)
						}
					} else {
						removeAgentOwnWorkspace(agentDir)
						slog.Warn("Attached to a worktree that is the main checkout or holds the project; its .scion is mounted read-only",
							"agent", agentName, "worktree", existingPath)
					}
				}
			}

			if !usedExistingWorktree {
				// No attached worktree: a record from an earlier attach no
				// longer applies.
				removeAgentOwnWorkspace(agentDir)
				// Worktree Creation (if needed)
				if agentWorkspace == "" {
					// Shared-workspace mode has no per-agent workspace directory to
					// create a worktree in. Refuse clearly instead of running git
					// worktree creation with an empty path.
					return fmt.Errorf("agent %q has no existing worktree for its branch in the project repository and the project uses a shared workspace, so there is no per-agent worktree path to create one in; pass a workspace path or re-create the agent", agentName)
				}
				worktreeStart := time.Now()
				// Remove existing workspace dir if it exists to allow worktree add
				if _, err := os.Lstat(agentWorkspace); err == nil {
					if err := filesGuard().removeAll(agentWorkspace); err != nil && errors.Is(err, ErrAgentFilesDeleteRefused) {
						return fmt.Errorf("failed to clear the workspace for the worktree: %w", err)
					}
				}
				// Remove a stale entry for this agent's own workspace path, so git
				// lets the worktree be added there again. Only that entry is
				// touched; when no repository holds the workspace there is nothing
				// of this agent's to remove (ptone/scion#5071).
				removeWorkspaceWorktreeEntry(agentWorkspace)

				worktreeBranch := branch
				if worktreeBranch == "" {
					// Use slugified agent name for valid git branch names
					worktreeBranch = api.Slugify(agentName)
				}

				// Pin the git-lfs endpoint from the broker-recorded origin (the hub
				// project's repository), not the live, agent-writable remote.origin.url.
				// On the linked-checkout route GitClone is cleared, so the recorded origin
				// arrives via the context; fall back to GitClone for the clone/hub-native
				// paths.
				recordedOrigin := api.RecordedOriginFromContext(ctx)
				if recordedOrigin == "" && gitClone != nil {
					recordedOrigin = gitClone.URL
				}
				if err := util.CreateWorktreeWithOrigin(agentWorkspace, worktreeBranch, recordedOrigin); err != nil {
					return fmt.Errorf("failed to create git worktree: %w", err)
				}
				util.Debugf("provision: worktree created in %s", time.Since(worktreeStart))
				// Register as sharer for refcounted teardown (I3). Fail loudly:
				// an untracked agent breaks the refcount (premature/leaked removal).
				root := gitRepoRoot
				if root == "" {
					var rootErr error
					root, rootErr = util.RepoRootDir(projectDir)
					if rootErr != nil {
						return fmt.Errorf("resolve repo root for sharer registration: %w", rootErr)
					}
				}
				if regErr := registerSharer(root, worktreeBranch, agentWorkspace, agentName); regErr != nil {
					return fmt.Errorf("register sharer (create): %w", regErr)
				}
			}
			return nil
		}
		if gitRepoRoot != "" {
			if err := provision.WithSharerLock(ctx, gitRepoRoot, false, true, runGitWorktree); err != nil {
				return "", "", nil, err
			}
		} else if err := runGitWorktree(ctx); err != nil {
			return "", "", nil, err
		}

	} else {
		// Case 3: Non-Git Repository (and no explicit workspace)
		agentWorkspace = "" // Using external mount, except in the project-configs branch below.
		if config.IsGlobalProjectDir(projectDir) {
			// The global project has no repository or externalized workspace
			// path of its own, so it owns a dedicated workspace directory
			// under its own project directory rather than mounting whatever
			// directory the CLI happened to be invoked from. Bootstrap it on
			// first use, the same way the sibling git-clone branch above
			// creates agentWorkspace. Namespaced by agentName, the same way
			// every other project type gives each agent its own workspace:
			// a bare ~/.scion/workspace shared by every global-project agent
			// would let two such agents silently read and write the same
			// files. agentName is already confirmed to be a single, safe
			// path element by checkAgentDirContained above.
			globalWorkspace := filepath.Join(projectDir, "workspace", agentName)
			if err := os.MkdirAll(globalWorkspace, 0755); err != nil {
				return "", "", nil, fmt.Errorf("failed to create global project workspace directory: %w", err)
			}
			workspaceSource = globalWorkspace
		} else if settings != nil && settings.WorkspacePath != "" {
			// Externalized project: use workspace-path from settings
			workspaceSource = settings.WorkspacePath
		} else if isProjectConfigsPath(projectDir) {
			// Hub-dispatched, non-git project whose projectDir was marker-
			// resolved (config.ResolveProjectMarker) to its externalized
			// ~/.scion/project-configs/<dir>/.scion: that directory holds
			// only the project's own configuration, never the project's
			// actual files, so mounting filepath.Dir(projectDir) directly
			// (the plain-externalized-project fallback below) would give
			// the agent an empty config directory to work in instead of a
			// real workspace. Use the same per-agent workspace shape the
			// git-clone and worktree branches above already create.
			agentWorkspace = filepath.Join(agentDir, "workspace")
			if err := os.MkdirAll(agentWorkspace, 0755); err != nil {
				return "", "", nil, fmt.Errorf("failed to create workspace directory: %w", err)
			}
		} else {
			// The workspace is the directory holding projectDir, so
			// projectDir must be a .scion directory: never mount the
			// parent of a bare directory (checkExplicitProjectPath refused
			// an explicit path above; this keeps every other way here
			// fail-closed).
			src, err := checkedPlainProjectWorkspaceSource(projectDir)
			if err != nil {
				return "", "", nil, &ProjectPathNotInitializedError{Path: projectPathForError(projectPath, projectDir)}
			}
			workspaceSource = src
		}
	}

	chain := rt.Chain
	finalScionCfg := rt.Config
	harnessConfigName := rt.HarnessConfigName
	templatePaths := rt.TemplatePaths
	hcDir := rt.HarnessConfigDir
	util.Debugf("ProvisionAgent: harness-config loaded from disk: path=%s harness=%q image=%q",
		hcDir.Path, hcDir.Config.Harness, hcDir.Config.Image)
	finalScionCfg.Harness = hcDir.Config.Harness
	finalScionCfg.HarnessConfig = harnessConfigName

	// Warn once about deprecated harness-specific fields the template chain
	// itself sets, before the harness-config layer is merged in.
	config.PrintDeprecationWarnings(rt.TemplateWarnings)

	// Merge harness-config scalars into finalScionCfg (harness-config is base, template overrides)
	hcCfg := &api.ScionConfig{}

	// Image and Kubernetes.ImagePullPolicy precedence (ptone/scion#2156:
	// settings win over the harness-config file's own default; an explicit template or
	// inline-config override, merged in below via finalScionCfg, still
	// outranks settings). Start from the on-disk harness-config file's
	// values, then let a Hub settings harness_configs.<h> entry (including
	// any profiles.<p>.harness_overrides.<h> override) replace them if set.
	// See docs-site/src/content/docs/reference/settings-precedence.md.
	hcImage := hcDir.Config.Image
	hcPullPolicy := hcDir.Config.ImagePullPolicy
	if settings != nil && harnessConfigName != config.ShellHarnessConfigName {
		if settingsHC, err := settings.ResolveHarnessConfig(profileName, harnessConfigName); err == nil {
			if settingsHC.Image != "" {
				hcImage = settingsHC.Image
				util.Debugf("ProvisionAgent: image overridden by settings harness-config %q: %s", harnessConfigName, hcImage)
			}
			if settingsHC.ImagePullPolicy != "" {
				hcPullPolicy = settingsHC.ImagePullPolicy
			}
		}
	}
	if hcImage != "" {
		hcCfg.Image = hcImage
	}
	if hcPullPolicy != "" {
		hcCfg.Kubernetes = &api.KubernetesConfig{ImagePullPolicy: hcPullPolicy}
	}
	if hcDir.Config.Model != "" {
		hcCfg.Model = hcDir.Config.Model
	}
	if len(hcDir.Config.Args) > 0 {
		hcCfg.CommandArgs = hcDir.Config.Args
	}
	if hcDir.Config.TaskFlag != "" {
		hcCfg.TaskFlag = hcDir.Config.TaskFlag
	}
	if hcDir.Config.Env != nil {
		hcCfg.Env, _ = BundleEnvLayer(hcDir.Config.Env)
	}
	if hcDir.Config.Volumes != nil {
		hcCfg.Volumes = hcDir.Config.Volumes
	}
	if hcDir.Config.AuthSelectedType != "" {
		hcCfg.AuthSelectedType = hcDir.Config.AuthSelectedType
	}
	// Harness-config is base layer; template config overrides it
	finalScionCfg = config.MergeScionConfig(hcCfg, finalScionCfg)
	// Ensure harness and harness_config fields are not overridden by the merge
	finalScionCfg.Harness = hcDir.Config.Harness
	finalScionCfg.HarnessConfig = harnessConfigName

	// Resolve model size aliases (small/medium/large → concrete model name)
	if finalScionCfg.Model != "" && hcDir.Config.ModelAliases != nil {
		resolved := config.ResolveModelAlias(finalScionCfg.Model, hcDir.Config.ModelAliases)
		if resolved != finalScionCfg.Model {
			util.Debugf("ProvisionAgent: resolved model alias %q → %q", finalScionCfg.Model, resolved)
			finalScionCfg.Model = resolved
		}
	}

	// 2d. Compose agent home directory
	homeCopyStart := time.Now()

	// Each layer's home/ is read without following a symbolic link and
	// written confined to the agent home (overlayHomeLayer).
	agentHomeDir, err := agenthome.OpenCreate(agentHome, 0755)
	if err != nil {
		return "", "", nil, fmt.Errorf("failed to open agent home: %w", err)
	}
	defer func() { _ = agentHomeDir.Close() }()

	// Step 1: Copy harness-config base home → agentHome
	if _, err := overlayHomeLayer(agentHomeDir, hcDir.OpenDir); err != nil {
		return "", "", nil, fmt.Errorf("failed to copy harness-config home %q: %w", harnessConfigName, err)
	}
	hcHookRels, hcHooksSuppressed, err := reconcileBundleHooksOnProvision(ctx, agentName, harnessConfigName, hcDir, agentHome)
	if err != nil {
		return "", "", nil, err
	}

	// Step 2: Copy template home → agentHome (overlay; template files win on conflict).
	// Defence in depth (security audit H1 / ptone/scion#8812 I1): shell
	// execution containers never inherit template home files (such as .bashrc
	// or .scion/hooks/pre-start.d); skip the template chain so they fall
	// through to the embedded default home floor only.
	templateHomeCopied := false
	if harnessConfigName != config.ShellHarnessConfigName {
		for _, tpl := range chain {
			copied, err := overlayHomeLayer(agentHomeDir, tpl.OpenDir)
			if err != nil {
				return "", "", nil, fmt.Errorf("failed to copy template home %s: %w", templateRef(tpl), err)
			}
			templateHomeCopied = templateHomeCopied || copied
		}
	}
	bundleHookRels := hcHookRels
	if !hcHooksSuppressed && len(hcHookRels) > 0 {
		bundleHookRels, err = subtractTemplateHookPaths(hcHookRels, chain)
		if err != nil {
			return "", "", nil, fmt.Errorf("failed to inspect template hooks: %w", err)
		}
	}
	if err := writeBundleHooksRecord(agentDir, bundleHookRels); err != nil {
		return "", "", nil, fmt.Errorf("failed to write harness-config hooks record: %w", err)
	}

	// Safety net: an agent must never come up without its base home files.
	// When the template chain is empty (e.g. the "default" template was not
	// found locally during resolution), copy the EMBEDDED default template
	// home directly from the binary. This is a floor, not a workaround for
	// a single broker — the embedded home contains .tmux.conf (pane-exited
	// hook for sandbox exit detection), .zshrc, .gitconfig, and .gemini.
	if !templateHomeCopied {
		slog.Warn("template chain produced no home files — applying embedded default template home as floor",
			"agent", agentName, "template", templateName)
		embeddedHome := "embeds/templates/default/home"
		if err := fs.WalkDir(config.EmbedsFS, embeddedHome, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			relPath, err := filepath.Rel(embeddedHome, path)
			if err != nil {
				return err
			}
			if relPath == "." {
				return nil
			}
			targetPath := filepath.Join(agentHome, relPath)
			if d.IsDir() {
				return os.MkdirAll(targetPath, 0755)
			}
			// Only write if the file does not already exist (harness-config
			// step 1 may have written files we should not overwrite).
			if _, statErr := os.Stat(targetPath); statErr == nil {
				return nil
			}
			data, readErr := config.EmbedsFS.ReadFile(path)
			if readErr != nil {
				return readErr
			}
			return os.WriteFile(targetPath, data, 0644)
		}); err != nil {
			slog.Warn("failed to apply embedded default template home",
				"agent", agentName, "error", err)
		}
	}

	// Step 3: Copy skills directories into harness-specific location
	resolved, err := harness.Resolve(ctx, harness.ResolveOptions{
		Name:          harnessConfigName,
		ProjectPath:   projectDir,
		TemplatePaths: templatePaths,
		ProfileName:   profileName,
		Settings:      settings,
		ConfigDirPath: api.HarnessConfigPathFromContext(ctx),
	})
	if err != nil {
		return "", "", nil, fmt.Errorf("failed to resolve harness for %q: %w", harnessConfigName, err)
	}
	// resolveTemplateAndHarnessConfig evaluated the same effective entry;
	// this check also ties the policy to this harness construction, as the
	// call-site guard requires for every one.
	if err := CheckHarnessConfigPolicy(ctx, harnessConfigName, resolved.Config); err != nil {
		return "", "", nil, err
	}
	// Clear the staged provisioning state (wrapper and whole bundle,
	// inputs/ included) before staging, for every harness
	// (resetStagedProvisioning): content copied from harness-config or
	// template home/ trees cannot land in the bundle, and the control plane
	// stages its inputs below.
	if err := resetStagedProvisioning(agentHome); err != nil {
		return "", "", nil, err
	}
	h := resolved.Harness
	util.Debugf("ProvisionAgent: harness implementation=%s for harness=%q", resolved.Implementation, finalScionCfg.Harness)
	skillsDir, err := harnessSkillsDir(h)
	if err != nil {
		return "", "", nil, err
	}
	// templateSkillNames records which skill directory names the current
	// template chain provides, independent of what may already be on disk
	// from a previous provisioning of this same agent home. Platform-skill
	// injection (Step 3a2) uses this — rather than a plain "does the
	// directory already exist" check — to decide precedence, so that
	// force-overwrite (reincarnation reprovisioning) can refresh a stale
	// platform skill without clobbering a template's intentional override.
	templateSkillNames := make(map[string]bool)
	if skillsDir != "" {
		names, err := installTemplateSkills(agentHome, chain, skillsDir)
		if err != nil {
			return "", "", nil, err
		}
		templateSkillNames = names
	}
	util.Debugf("provision: home/skills copy completed in %s", time.Since(homeCopyStart))

	// Step 3a2: Inject platform skills from embedded resources
	hubEnabled := platformSkillsHubEnabled(ctx, settings)
	installedPlatformSkills := make(map[string]bool)
	injCtx := workspaceSkillsInjectionContext{
		IsGit:              isGitWorkspace,
		HubEnabled:         hubEnabled,
		JiraEnabled:        isJiraEnabledFromContext(ctx),
		ForceOverwrite:     api.IsReprovisionFromContext(ctx),
		TemplateSkillNames: templateSkillNames,
		ExperimentOn:       experimentOn(ctx, settings),
		Installed:          installedPlatformSkills,
	}
	if skillsDir != "" {
		if err := injectPlatformSkills(resources.PlatformSkillsFS(), agentHome, skillsDir, injCtx); err != nil {
			return "", "", nil, fmt.Errorf("failed to inject platform skills: %w", err)
		}
	}

	hcRevision := config.ComputeHarnessConfigRevision(hcDir.Path)
	skillCtx := contextWithLocalSkillProvenance(ctx, collectLocalSkillProvenance(hcDir, hcRevision, chain, skillsDir, installedPlatformSkills))

	// Step 3b: Resolve and install referenced skills from skill bank, and
	// write the resolution record (S4).
	resolvedSkillsRecord, err := resolveAndInstallSkills(skillCtx, agentName, projectDir, h, agentHome, finalScionCfg.Skills)
	if err != nil {
		return "", "", nil, err
	}

	// Step 3c: Stage agent plugins (hub.agent_plugins). Bundles are staged
	// into inputs/plugins/ even when this harness cannot install them, so a
	// later harness-config switch at Start works without a re-provision.
	templatePlugins := hasAgentPlugins(chain)
	if !templatePlugins && inlineCfg != nil && len(inlineCfg.AgentPlugins) > 0 {
		// Only the inline config declares agent_plugins: nothing to stage,
		// but say why it is ignored.
		if !agentPluginsEnabled(ctx, settings) {
			addStartWarning(ctx, "agent_plugins: ignored: experiment hub.agent_plugins is off")
		} else {
			warnInlineAgentPlugins(ctx, inlineCfg, nil)
		}
	}
	if templatePlugins {
		switch {
		case !agentPluginsEnabled(ctx, settings):
			addStartWarning(ctx, "agent_plugins: ignored: experiment hub.agent_plugins is off")
		case !isContainerScriptHarness(h):
			addStartWarning(ctx, fmt.Sprintf("agent_plugins: ignored: harness %q is not a container-script harness", harnessConfigName))
		default:
			sources := agentPluginTemplateSources(chain)
			warnInlineAgentPlugins(ctx, inlineCfg, sources)
			res, err := agentplugin.Stage(ctx, agentplugin.StageRequest{
				Chain:              sources,
				AgentHome:          agentHome,
				ReservedSkillNames: reservedSkillNames(sortedKeys(templateSkillNames), platformSkillNames(), resolvedSkillNames(resolvedSkillsRecord)),
				Limits:             agentplugin.DefaultLimits,
			})
			if err != nil {
				return "", "", nil, fmt.Errorf("agent plugins: %w", err)
			}
			for _, d := range res.Diagnostics {
				addStartWarning(ctx, d.String())
			}
			if res.Index != nil && agentPluginsCapabilityMissing(h) {
				addStartWarning(ctx, unsupportedAgentPluginsMessage(harnessConfigName, h))
			}
		}
	}

	// Steps 4 and 5: inject the agent instructions and the system prompt.
	systemPromptRendered, err := injectPromptFiles(h, agentHome, chain, finalScionCfg, inlineCfg, injCtx.ExperimentOn)
	if err != nil {
		return "", "", nil, err
	}

	// 2e. Merge settings env, volumes and auth if available. The volumes,
	// like the harness-config image, pull policy and volumes above, are
	// environment values: kept in the returned config, not persisted
	// (ptone/scion#4561). Skipped entirely for the reserved "shell" harness
	// config so broker settings/profile overlays cannot inject env, volumes,
	// or auth into an execution container (ptone/scion#8812 §3.2, §14).
	if settings != nil && harnessConfigName != config.ShellHarnessConfigName {
		hConfig, err := settings.ResolveHarnessConfig(profileName, harnessConfigName)
		if err == nil {
			settingsCfg := &api.ScionConfig{}
			if hConfig.Env != nil {
				settingsCfg.Env, _ = sanitizeHarnessConfigEnv(hConfig.Env, "settings", false)
			}
			if hConfig.Volumes != nil {
				settingsCfg.Volumes = hConfig.Volumes
			}
			if hConfig.AuthSelectedType != "" {
				settingsCfg.AuthSelectedType = hConfig.AuthSelectedType
			}
			// settings.Telemetry is deliberately NOT merged here
			// (ptone/scion#4241). finalScionCfg is persisted to
			// scion-agent.json below, where a baked settings value would
			// rank as agent config at Start, above the hub default
			// telemetry tier, and later settings changes would never reach
			// the agent. Start applies settings telemetry in its own tier
			// on every start.
			//
			// Template has highest priority IN THIS MERGE, so it overrides
			// settings here. We construct a config with ONLY the settings env,
			// then merge finalScionCfg over it.
			//
			// This is no longer the whole story for the CONTAINER env. In
			// broker mode, harness-config env is separately injected into
			// opts.Env by resolveAuthEnvOverlay (run.go), and opts.Env is
			// passed as extraEnv to buildAgentEnv (run.go), where it overrides
			// finalScionCfg.Env. So for a key declared by both the template and
			// the harness config, the harness-config value is what reaches the
			// container, even though the template wins the merge below.
			// Pinned by TestBrokerMode_HarnessConfigEnvOutranksTemplateEnv.
			finalScionCfg = config.MergeScionConfig(settingsCfg, finalScionCfg)
		}
	}

	// Limits: the template and inline config (both merged into
	// finalScionCfg at step 2b) are the agent's own and are persisted; the
	// hub operational agent_defaults and then this broker's settings.yaml
	// defaults fill only what they leave unset (applyDefaultLimits). Those
	// defaults are applied to the returned config here and again by Start
	// on every start, never persisted (ptone/scion#623), so a later change
	// to either reaches the agent at its next start.
	//
	// The hub sends nothing in file mode, so the hub tier never fires there
	// and a co-located broker applies the same settings.yaml values itself
	// at the bottom tier. The rank of hub agent_defaults is therefore
	// mode-dependent — bottom of the broker chain in file mode, just above
	// broker settings in Postgres mode. That is deliberate; see design
	// §3.2.4 and alternative A7.
	//
	// Note the asymmetry for Resources: hub agent_defaults.resources ranks
	// above default_resources ONLY. Broker profile resources and harness
	// overrides win per-field over it, while broker default_max_turns loses
	// to hub default_max_turns. That is the conservative direction (§3.2.4
	// explicitly does not want hub defaults silently overriding broker
	// profile resources). Resources are resolved by
	// resolveEnvironmentResources below and again by Start, never persisted.
	ownLimits := limitsOf(finalScionCfg)
	applyDefaultLimits(ctx, finalScionCfg, settings)

	// Resources: settings default_resources < hub agent_defaults.resources
	// < profile resources < the agent's own < profile harness_overrides, then
	// the built-in CPU default as the LOWEST-priority tier
	// (applyEnvironmentResources). Docker and Podman emit cgroup flags only
	// for non-empty fields, so an agent with no CPU limit runs completely
	// unconstrained and can saturate every core on the host; only the CPU
	// limit is filled in, and only when nothing else supplied one. Gated by
	// runtime.enforce_resource_defaults (default true). The built-in limit
	// also never conflicts with a larger CPU request (ptone/scion#3407).
	//
	// These are environment values: they are applied to the config returned
	// here, but not persisted to scion-agent.json; Start applies them from
	// current settings on every start (ptone/scion#4561).
	applyEnvironmentResources(ctx, finalScionCfg, settings, profileName, harnessConfigName)

	// Mount the resolved workspace if an external source was determined
	var workspaceVolume *api.VolumeMount
	if workspaceSource != "" {
		workspaceVolume = &api.VolumeMount{
			Source:   workspaceSource,
			Target:   "/workspace",
			ReadOnly: false,
		}
		finalScionCfg.Volumes = append(finalScionCfg.Volumes, *workspaceVolume)
	}
	if explicitWorkspace {
		finalScionCfg.ExplicitWorkspace = true
	}
	if emptyPerAgent {
		finalScionCfg.EmptyPerAgentWorkspace = true
	}

	// Update agent-specific scion-agent.json
	if finalScionCfg == nil {
		finalScionCfg = &api.ScionConfig{}
	}

	// Create the Info object which will go into agent-info.json.
	// Use the resolved template name from the chain (human-friendly) rather
	// than the raw templateName which may be a cache path or remote URI. A
	// content-hash cache directory is never recorded as the name; the slug
	// carried in ctx is used instead when known.
	// Shell execution containers record no template (security audit H1-R) so
	// subsequent Starts never resolve a local "default" template chain.
	var displayTemplateName, templateHash string
	if harnessConfigName != config.ShellHarnessConfigName {
		displayTemplateName, templateHash = infoTemplateFields(ctx, templateName, chain)
	}
	projectID, _ := config.ReadProjectID(projectDir)
	info := &api.AgentInfo{
		Project:                  projectName,
		ProjectID:                projectID,
		ProjectPath:              projectDir,
		Name:                     agentName,
		Template:                 displayTemplateName,
		TemplateHash:             templateHash,
		TemplateContentHash:      api.TemplateContentHashFromContext(ctx),
		HarnessConfig:            harnessConfigName,
		HarnessConfigContentHash: api.HarnessConfigContentHashFromContext(ctx),
		HarnessConfigRevision:    hcRevision,
		HarnessConfigSource:      string(hcDir.Source),
		Model:                    finalScionCfg.Model,
		Profile:                  profileName,
	}
	if optionalStatus != "" {
		info.Phase = optionalStatus
	} else {
		info.Phase = "created"
	}
	// info.Image is kept for display and listing only (agent list, the
	// broker's agent response); Start never reads it. The request image
	// Start replays is recorded in broker-side image provenance below.
	if agentImage != "" {
		info.Image = agentImage
	}
	if explicitImage != "" {
		info.ExplicitImage = explicitImage
	}
	if explicitPullPolicy != "" {
		info.ExplicitImagePullPolicy = explicitPullPolicy
	}
	// Persist the broker-provisioned worktree's repo root now, if the ctx
	// signal validates against workspaceSource: run.go's Start does not
	// always run after this call returns — the hub's provision-only flow
	// (Manager.Provision, DispatchAgentProvision) can provision an agent
	// without starting it in the same dispatch, and a later start/restart
	// carries no ctx signal of its own. (Reprovision is clone-per-agent only
	// today, so it never carries this signal; if it gains worktree support,
	// this call already covers it, since Reprovision also reaches
	// ProvisionAgent directly.) Start still carries its own call to the same
	// gate, for the one case this function never runs at all: GetAgent
	// skipping ProvisionAgent because the agent directory already exists.
	// See persistProvisionedWorktreeRepoRootIfValid.
	persistProvisionedWorktreeRepoRootIfValid(agentDir, api.ProvisionedWorktreeRepoRootFromContext(ctx), workspaceSource, agentRuntimeFromContext(ctx), finalScionCfg.Volumes)

	// Record the project's repository root for a git project (Case 2), so
	// every later start reads it from this record instead of deriving it
	// from the workspace. Written only when agentDir is outside every
	// mount of the agent (writeRepoRootRecord).
	if projectRepoRoot != "" && api.ProvisionedWorktreeRepoRootFromContext(ctx) == "" {
		recordWorkspace := agentWorkspace
		if recordWorkspace == "" {
			recordWorkspace = workspaceSource
		}
		if err := writeRepoRootRecord(agentDir, projectRepoRoot, repoRootSourceProvision,
			agentMountSources(recordWorkspace, projectRepoRoot, agentRuntimeFromContext(ctx), finalScionCfg.Volumes)); err != nil {
			slog.Info("provision: repository root not recorded; the agent starts without a repository root mount",
				"agent", agentName, "reason", err)
		}
	}

	// scion-agent.json carries only the requester's own environment values
	// (the inline image, kubernetes, resources and volumes), the workspace
	// mount resolved above, the agent's own limits (ptone/scion#623), and
	// the agent's own inline env (no bundle or settings harness-config env).
	// The harness-config file, settings, profile, hub default and built-in
	// values merged into finalScionCfg are applied by Start from current
	// settings and bundle on every start, so later changes reach the agent on
	// its next start (ptone/scion#4561). The returned config keeps the merged
	// values (see the reload below).
	var ownEnvVars map[string]string
	if inlineCfg != nil {
		ownEnvVars = inlineCfg.Env
	}
	persistedCfg := withOwnEnv(withLimits(withEnvironment(finalScionCfg, provisionedAgentEnvironment(inlineCfg, workspaceVolume)), ownLimits), ownEnvVars)
	agentCfgData, err := json.MarshalIndent(persistedCfg, "", "  ")
	if err != nil {
		return "", "", nil, fmt.Errorf("failed to marshal agent config: %w", err)
	}
	if err := WriteAgentConfigFile(agentDir, agentCfgData); err != nil {
		return "", "", nil, fmt.Errorf("failed to write agent config: %w", err)
	}
	// Record each image input at its own tier (ptone/scion#1799), so Start
	// never has to reuse the merged finalScionCfg.Image — which folds in
	// the inline, settings and profile values of this moment. No template
	// image is recorded: a template's image is an ignored environment key
	// (ptone/scion#4524). Image provenance is recorded in broker-side agent
	// state (the agent dir), never in the agent home, which is inside a
	// container mount.
	if err := writeImageProvenance(agentDir, imageProvenance{
		RequestImage:          agentImage,
		InlineImage:           explicitImage,
		InlineImagePullPolicy: explicitPullPolicy,
		Profile:               profileName,
		Template:              displayTemplateName,
		TemplateHash:          templateHash,
	}); err != nil {
		return "", "", nil, fmt.Errorf("failed to write image provenance: %w", err)
	}
	// Record the run that owns these files (ptone/scion#2675) in the
	// host-owned HostStateFile in agentDir, never in agent-info.json
	// (ptone/scion#4771): a delete naming a different run then leaves them
	// alone. A provision with no run (provision-only, reprovision) leaves
	// the record as it is, since the files still belong to that run's
	// runtime entry (and copies a legacy agent-info.json runId into it,
	// below). A failure (including a record that would not land in
	// agentDir) is logged and the provision carries on, as for the
	// agent-info.json write below.
	ownerTarget := RunOwnerTarget{
		ProjectPath:     projectPath,
		AgentName:       agentName,
		HubProjectID:    api.HubProjectIDFromContext(ctx),
		SharedWorkspace: sharedWorkspace,
	}
	// Transitional (ptone/scion#4771): the agent-info.json rewrite below
	// would drop a runId an older broker left there, so a provision
	// without a run (reincarnate, provision-only) first copies it into the
	// host state file (migrateLegacyRunOwner, which never replaces a run
	// already recorded), keeping the owner base carried over. When the
	// copy does not succeed, the rewrite keeps the value as it was read.
	if runID := api.RunIDFromContext(ctx); runID != "" {
		if err := recordRunOwnerInAgentDir(ownerTarget, agentDir, runID); err != nil {
			slog.Warn("Provision: failed to record the run in the host state file; a delete for this run may leave the agent's files behind",
				"agent", agentName, "run_id", runID, "error", err)
		}
	} else {
		recorded, legacy, err := migrateLegacyRunOwner(ownerTarget, func(legacy string) (bool, error) {
			return recordLegacyRunOwnerInAgentDir(ownerTarget, agentDir, legacy)
		})
		if err != nil {
			slog.Warn("Provision: failed to copy the legacy run ID into the host state file; keeping it in agent-info.json",
				"agent", agentName, "error", err)
		}
		if legacy != "" && !recorded {
			// Not copied: keep it as it was read, as updateSavedAgentInfo
			// does, for the legacy fallback read.
			info.RunID = legacy
		}
	}

	// Now attach Info to the config object for return and for writing agent-info.json
	finalScionCfg.Info = info

	// Write agent-info.json to home for container access
	if finalScionCfg.Info != nil {
		// Temp file and rename, so a reader never sees a truncated
		// file (#4681). No container runs during provisioning; the
		// lock keeps the write ordered with any other host writer.
		// A reprovision rewrites a file sciontool has written to, so keys
		// api.AgentInfo has no field for (toolName, activitySource, ...)
		// are carried over from the current file (ptone/scion#4680).
		infoPath := filepath.Join(agentHome, "agent-info.json")
		if err := agentinfolock.Update(infoPath, agentinfolock.Options{}, func() error {
			// A missing, unreadable or corrupt current file has nothing to
			// keep: the write then equals a plain marshal.
			orig, _ := readHomeAgentInfo(agentHome)
			infoData, err := marshalAgentInfoKeepUnknown(orig, finalScionCfg.Info)
			if err != nil {
				return err
			}
			return writeAgentInfoFile(infoPath, infoData, 0o644)
		}); err != nil {
			slog.Warn("Provision: failed to write agent-info.json",
				"agent", agentName, "error", err)
		}
	}

	// Reconcile scion-services.yaml for sciontool to consume at container startup
	if err := reconcileServicesFile(agentHome, finalScionCfg.Services); err != nil {
		return "", "", nil, err
	}

	// 2f. Configure git credential helper for shared-workspace projects.
	// The credential helper is written to $HOME/.gitconfig so it doesn't
	// pollute the shared workspace. This pre-configures a basic credential
	// helper using GITHUB_TOKEN env var, scoped to the host of the project's
	// recorded git remote (the hub's token remote), so the token is offered
	// to that host only; without a recorded remote no helper is written.
	// When GitHub App is enabled, sciontool init's
	// configureSharedWorkspaceGit() will upgrade this to use
	// `sciontool credential-helper` for on-demand token refresh.
	scope, scoped := provision.TokenRemoteCredentialScope(api.GitTokenRemoteFromContext(ctx))
	if api.IsSharedWorkspaceFromContext(ctx) && scoped {
		gitconfigPath := filepath.Join(agentHome, ".gitconfig")
		credentialSection := "\n[credential \"" + scope + "\"]\n\thelper = !f() { echo \"username=oauth2\"; echo \"password=${GITHUB_TOKEN}\"; }; f\n"
		// Append to existing .gitconfig (which may have [safe] directory config)
		f, err := os.OpenFile(gitconfigPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
		if err != nil {
			return "", "", nil, fmt.Errorf("failed to open .gitconfig for credential helper: %w", err)
		}
		if _, err := f.WriteString(credentialSection); err != nil {
			_ = f.Close()
			return "", "", nil, fmt.Errorf("failed to write credential helper to .gitconfig: %w", err)
		}
		_ = f.Close()
		util.Debugf("provision: configured git credential helper for shared workspace in %s", gitconfigPath)
	}

	// Record the per-agent inputs staged above (the control plane is their
	// only writer since resetStagedProvisioning cleared the bundle), so Start
	// can restage exactly this content on every launch.
	// A harness that is not container-script stages no inputs; its record is
	// created empty, so a later switch to a container-script harness never
	// treats this agent as one provisioned before the record existed.
	if _, isContainerScript := h.(*harness.ContainerScriptHarness); isContainerScript {
		if err := snapshotControlPlaneInputs(agentDir, agentHome); err != nil {
			return "", "", nil, fmt.Errorf("record harness inputs: %w", err)
		}
	} else if err := resetControlPlaneInputsRecord(agentDir); err != nil {
		return "", "", nil, fmt.Errorf("record harness inputs: %w", err)
	}
	// The secrets record is created empty when absent and otherwise kept: a
	// re-render does not stage secrets, which are recorded on start.
	if err := ensureSecretsRecord(agentDir); err != nil {
		return "", "", nil, fmt.Errorf("record harness secrets: %w", err)
	}
	// The files rendered above are the new baseline for the start-time
	// re-render of provision-rendered keys (rerender.go): drop the
	// fingerprints of the previous generation's renders, and record where
	// the system prompt was rendered for a harness that reads it from the
	// agent home.
	var systemPromptPaths []string
	if _, isContainerScript := h.(*harness.ContainerScriptHarness); !isContainerScript && systemPromptRendered {
		if systemPromptPaths, err = systemPromptTargets(h); err != nil {
			return "", "", nil, fmt.Errorf("reset rerender record: %w", err)
		}
	}
	if err := resetRerenderRecord(agentDir, systemPromptPaths); err != nil {
		return "", "", nil, fmt.Errorf("reset rerender record: %w", err)
	}

	// 3. Harness provisioning
	if err := h.Provision(ctx, agentName, agentDir, agentHome, agentWorkspace); err != nil {
		return "", "", nil, fmt.Errorf("harness provisioning failed: %w", err)
	}

	// Stage capture-auth assets (capture_auth.py + capture-auth-config.json)
	// into the harness bundle so they are available at a known path in the
	// container when permitted by the context's harness-config policy.
	// Container-script harnesses stage these during their own Provision();
	// this path handles non-container-script fallbacks.
	stageFallbackCaptureAuthAssets(ctx, agentName, h, harnessConfigName, hcDir, agentHome, nil)

	// Reload config to get harness updates (e.g. Env vars injected by harness).
	// The reloaded file holds only the agent's own environment values; the
	// returned config carries the effective ones merged above (for the
	// create response and other callers), which Start re-derives from
	// current settings on every start (ptone/scion#4561).
	// The same holds for the default limits (ptone/scion#623).
	effectiveEnv := environmentOf(finalScionCfg)
	effectiveLimits := limitsOf(finalScionCfg)
	effectiveEnvVars := maps.Clone(finalScionCfg.Env)
	reloadTpl := &config.Template{Path: agentDir}
	if updatedCfg, err := reloadTpl.LoadConfig(); err == nil {
		updatedCfg.Info = finalScionCfg.Info // Re-attach info
		if len(updatedCfg.Env) > 0 {
			if effectiveEnvVars == nil {
				effectiveEnvVars = make(map[string]string, len(updatedCfg.Env))
			}
			for k, v := range updatedCfg.Env {
				effectiveEnvVars[k] = v
			}
		}
		finalScionCfg = withOwnEnv(withLimits(withEnvironment(updatedCfg, effectiveEnv), effectiveLimits), effectiveEnvVars)
	} else {
		fmt.Fprintf(os.Stderr, "Warning: failed to reload agent config after harness provisioning: %v\n", err)
	}

	util.Debugf("provision: total ProvisionAgent completed in %s", time.Since(provisionStart))
	slog.Info("provision: agent provisioning complete", "agent", agentName,
		"elapsed_ms", time.Since(provisionStart).Milliseconds())
	return agentHome, agentWorkspace, finalScionCfg, nil
}

// skillFrontmatter holds parsed YAML frontmatter from SKILL.md files.
type skillFrontmatter struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
	InjectWhen  string `yaml:"inject_when"`
	// Experiment names the experiment this file requires (skill_gate.go):
	// on SKILL.md it gates the whole skill, on any other *.md the file.
	Experiment string `yaml:"experiment"`
}

// parseSkillFrontmatter extracts YAML frontmatter from a SKILL.md file.
// Returns zero-value skillFrontmatter if no frontmatter is found.
func parseSkillFrontmatter(data []byte) skillFrontmatter {
	content := strings.ReplaceAll(string(data), "\r\n", "\n")
	if !strings.HasPrefix(content, "---\n") {
		return skillFrontmatter{}
	}
	end := strings.Index(content[4:], "\n---")
	if end < 0 {
		return skillFrontmatter{}
	}
	var fm skillFrontmatter
	if err := yaml.Unmarshal([]byte(content[4:4+end]), &fm); err != nil {
		util.Debugf("provision: failed to parse SKILL.md frontmatter: %v", err)
	}
	return fm
}

type jiraEnabledContextKey struct{}

func contextWithJiraEnabled(ctx context.Context) context.Context {
	return context.WithValue(ctx, jiraEnabledContextKey{}, true)
}

func isJiraEnabledFromContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(jiraEnabledContextKey{}).(bool)
	return v
}

// workspaceSkillsInjectionContext holds the context needed to evaluate
// conditional injection of platform skills.
type workspaceSkillsInjectionContext struct {
	IsGit       bool
	HubEnabled  bool
	JiraEnabled bool
	// ForceOverwrite re-injects a platform skill even when a directory of the
	// same name already exists in the agent's home, provided it wasn't just
	// placed there by a template in this same provisioning call (which still
	// takes precedence — see TemplateSkillNames). Set for reincarnation
	// reprovisioning (design §3.4), where a newer broker binary may carry
	// updated platform-skill content that a plain existence check would
	// otherwise leave stale.
	ForceOverwrite bool
	// TemplateSkillNames holds the skill directory names provided by the
	// current template chain (independent of what's already on disk), so
	// ForceOverwrite can still respect "template skills take precedence"
	// rather than clobbering a template's intentional override.
	TemplateSkillNames map[string]bool
	// ExperimentOn reports whether an experiment is on for this agent
	// (experimentOn). It drives the experiment gates of platform skills
	// (skill_gate.go); nil means every gate is off.
	ExperimentOn func(id string) bool
	// Installed, when non-nil, records each platform skill name that
	// injectPlatformSkills actually installed into the agent home.
	Installed map[string]bool
}

// platformSkillsHubEnabled reports whether hub_enabled platform skills are
// injected: always for an agent a broker provisions, and for a local agent
// when a hub endpoint is configured. hub.enabled is not consulted.
func platformSkillsHubEnabled(ctx context.Context, settings *config.VersionedSettings) bool {
	return api.IsBrokerModeFromContext(ctx) || (settings != nil && settings.IsHubConfigured())
}

// shouldInjectSkill checks whether a skill should be injected based on its
// inject_when frontmatter condition and the current provisioning context.
func shouldInjectSkill(fm skillFrontmatter, injCtx workspaceSkillsInjectionContext) bool {
	switch fm.InjectWhen {
	case "":
		return true
	case "git_workspace":
		return injCtx.IsGit
	case "hub_enabled":
		return injCtx.HubEnabled
	case "jira_enabled":
		return injCtx.JiraEnabled
	default:
		util.Debugf("provision: unknown inject_when=%q for skill %q, skipping", fm.InjectWhen, fm.Name)
		return false
	}
}

// loadMandatoryPreamble reads all .md files from the mandatory boilerplate FS
// in lexical filename order and concatenates them separated by double newlines.
// Each file's experiment gates are applied first (gateMarkdown, as for
// platform skills), with isOn as the state source; nil isOn means every gate
// is off. Returns nil if the FS contains no non-empty .md files.
func loadMandatoryPreamble(boilerplateFS fs.FS, isOn func(string) bool) ([]byte, error) {
	if boilerplateFS == nil {
		return nil, nil
	}
	entries, err := fs.ReadDir(boilerplateFS, ".")
	if err != nil {
		return nil, fmt.Errorf("read mandatory boilerplate: %w", err)
	}
	gate := skillExperimentGate(isOn)
	var parts [][]byte
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		data, err := fs.ReadFile(boilerplateFS, e.Name())
		if err != nil {
			return nil, fmt.Errorf("read mandatory boilerplate %s: %w", e.Name(), err)
		}
		data, keep := gateMarkdown(e.Name(), data, gate)
		if !keep {
			continue
		}
		if len(bytes.TrimSpace(data)) > 0 {
			parts = append(parts, bytes.TrimRight(data, "\r\n"))
		}
	}
	if len(parts) == 0 {
		return nil, nil
	}
	return bytes.Join(parts, []byte("\n\n")), nil
}

// composeInstructions prepends the mandatory preamble to template content.
// If preamble is nil/empty, returns templateContent unchanged.
// If templateContent is nil/empty, returns preamble alone.
func composeInstructions(preamble, templateContent []byte) []byte {
	if len(preamble) == 0 {
		return templateContent
	}
	if len(bytes.TrimSpace(templateContent)) == 0 {
		return preamble
	}
	result := make([]byte, 0, len(preamble)+2+len(templateContent))
	result = append(result, preamble...)
	result = append(result, '\n', '\n')
	result = append(result, templateContent...)
	return result
}

// injectPlatformSkills copies platform skills from the embedded filesystem
// into the agent's skills directory. Skills with inject_when conditions are
// evaluated against the injection context (e.g. git_workspace skills are
// only injected when isGit is true). Template skills take precedence: if the
// current template chain provides a skill with the same directory name
// (injCtx.TemplateSkillNames), the platform skill is skipped.
//
// Experiment gates (skill_gate.go) are applied from injCtx.ExperimentOn: a
// skill whose SKILL.md names an experiment that is off is skipped (and, on
// ForceOverwrite, a platform-owned copy is removed), and the installed tree
// is the gated view, so gated-off files and blocks never reach the agent.
//
// Otherwise, a platform skill whose directory already exists on disk is
// normally left alone (idempotent restart/resume). injCtx.ForceOverwrite
// (reincarnation reprovisioning) refreshes it instead, so a newer broker
// binary's platform-skill content actually reaches an agent that already had
// an older copy — a plain existence check cannot distinguish "up to date"
// from "stale leftover from a previous generation".
func injectPlatformSkills(
	skillsFS fs.FS,
	agentHome string,
	skillsDir string,
	injCtx workspaceSkillsInjectionContext,
) error {
	entries, err := fs.ReadDir(skillsFS, ".")
	if err != nil {
		return fmt.Errorf("failed to read platform skills FS: %w", err)
	}
	home, err := agenthome.Open(agentHome)
	if err != nil {
		return err
	}
	defer func() { _ = home.Close() }()

	gate := skillExperimentGate(injCtx.ExperimentOn)
	view := gatedView(skillsFS, gate)

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		skillName := entry.Name()

		skillMDData, err := fs.ReadFile(skillsFS, skillName+"/SKILL.md")
		if err != nil {
			util.Debugf("provision: platform skill %q has no SKILL.md, skipping", skillName)
			continue
		}

		fm := parseSkillFrontmatter(skillMDData)
		if !shouldInjectSkill(fm, injCtx) {
			util.Debugf("provision: skipping platform skill %q (inject_when=%q not satisfied)", skillName, fm.InjectWhen)
			if injCtx.ForceOverwrite && !injCtx.TemplateSkillNames[skillName] {
				if err := home.RemoveAll(skillRel(skillsDir, skillName)); err != nil {
					return fmt.Errorf("failed to remove unsatisfied platform skill %s: %w", skillName, homeSkillError(skillName, err))
				}
			}
			continue
		}

		if fm.Experiment != "" && !gate(fm.Experiment) {
			util.Debugf("provision: skipping platform skill %q (experiment %q is off)", skillName, fm.Experiment)
			// Reincarnation reprovisions from the current state: a copy
			// installed while the experiment was on is removed, unless the
			// template chain owns that name. A Skill Bank skill of the same
			// name is installed again by the next step.
			if injCtx.ForceOverwrite && !injCtx.TemplateSkillNames[skillName] {
				if err := home.RemoveAll(skillRel(skillsDir, skillName)); err != nil {
					return fmt.Errorf("failed to remove gated-off platform skill %s: %w", skillName, homeSkillError(skillName, err))
				}
			}
			continue
		}

		// Template skills take precedence, regardless of ForceOverwrite: a
		// template's intentional override must never be clobbered by the
		// platform default.
		if injCtx.TemplateSkillNames[skillName] {
			util.Debugf("provision: platform skill %q skipped (template skill takes precedence)", skillName)
			continue
		}

		rel := skillRel(skillsDir, skillName)
		if !injCtx.ForceOverwrite {
			// Any entry there, a link included (never followed), counts
			// as present: idempotent restart/resume.
			_, err := home.Lstat(rel)
			if err == nil {
				util.Debugf("provision: platform skill %q skipped (already present)", skillName)
				continue
			}
			if !errors.Is(err, fs.ErrNotExist) {
				return homeSkillError(skillName, err)
			}
		}

		// InstallTreeFS replaces whatever is at rel as a whole (a link
		// there is removed, never followed), so a refreshed platform skill
		// keeps no stale file from an earlier generation. rel is
		// platform-owned at this point: the TemplateSkillNames check above
		// already exempted anything template-owned.
		if err := home.InstallTreeFS(view, skillName, rel, skillTreeLimits); err != nil {
			return fmt.Errorf("failed to copy platform skill %s: %w", skillName, homeSkillError(skillName, err))
		}
		if injCtx.Installed != nil {
			injCtx.Installed[skillName] = true
		}
		util.Debugf("provision: injected platform skill %q into %s", skillName, rel)
	}

	return nil
}

// SavedProfileState says where SavedProfileOnDisk found an agent's profile.
type SavedProfileState int

const (
	// SavedProfileMissing: the agent has no agent-info.json (it was never
	// provisioned on this host, or projectPath does not resolve).
	SavedProfileMissing SavedProfileState = iota
	// SavedProfileFound: the profile is the Profile in agent-info.json.
	SavedProfileFound
	// SavedProfileUnreadable: agent-info.json exists but could not be read
	// or parsed; the profile is the provisioned one from the image
	// provenance record when there is one, else "".
	SavedProfileUnreadable
)

// SavedProfileOnDisk returns the saved profile of the agent agentName in
// projectPath on this host, as the start path would see it, for the hub's
// built-in profile reference count (ptone/scion#5113). It reads
// agent-info.json via readSavedAgentInfo (GetResolvedProjectDir,
// then GetAgentHomePath). When that file exists but cannot be used, the
// start path's runtime selection would use the provisioned profile from the
// image provenance record (ProvisionedProfile), so that is returned instead.
// sharedWorkspace and hubProjectID are passed to ProvisionedProfile.
//
// It is read-only and has no other side effects (no writes, no caches, no
// logging), so the rebuild preflight can call it directly.
func SavedProfileOnDisk(projectPath, agentName string, sharedWorkspace bool, hubProjectID string) (string, SavedProfileState) {
	info, state := readSavedAgentInfo(agentName, projectPath)
	switch state {
	case SavedProfileFound:
		return info.Profile, SavedProfileFound
	case SavedProfileUnreadable:
		if profile, ok, err := ProvisionedProfile(projectPath, agentName, sharedWorkspace, hubProjectID, false); err == nil && ok {
			return profile, SavedProfileUnreadable
		}
		return "", SavedProfileUnreadable
	default:
		return "", SavedProfileMissing
	}
}

func getSavedAgentInfo(agentName string, projectPath string) *api.AgentInfo {
	info, _ := readSavedAgentInfo(agentName, projectPath)
	return info
}

// readSavedAgentInfo reads agent agentName's agent-info.json in projectPath:
// the one reader behind GetSavedPhase and SavedProfileOnDisk, so they always
// look at the same file. info is non-nil only when state is
// SavedProfileFound.
func readSavedAgentInfo(agentName string, projectPath string) (*api.AgentInfo, SavedProfileState) {
	projectDir, err := config.GetResolvedProjectDir(projectPath)
	if err != nil {
		return nil, SavedProfileMissing
	}
	// Read confined to the agent home (readHomeAgentInfo): a link, a
	// non-regular file or a second hard link at agent-info.json is
	// unreadable, never read through.
	data, err := readHomeAgentInfo(config.GetAgentHomePath(projectDir, agentName))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, SavedProfileMissing
	}
	if err != nil {
		return nil, SavedProfileUnreadable
	}
	var info api.AgentInfo
	if err := json.Unmarshal(data, &info); err != nil {
		return nil, SavedProfileUnreadable
	}
	return &info, SavedProfileFound
}

// hasRuntimeEntry reports whether the runtime holds an entry for opts.Name
// in its project, or cannot tell (a List error).
func (m *AgentManager) hasRuntimeEntry(ctx context.Context, opts api.StartOptions) bool {
	if m.Runtime == nil {
		return false
	}
	projectName := ""
	if projectDir, err := config.GetResolvedProjectDir(opts.ProjectPath); err == nil {
		projectName = config.GetProjectName(projectDir)
	}
	projectID := ""
	if opts.Env != nil {
		projectID = opts.Env["SCION_PROJECT_ID"]
	}
	entries, err := m.listRuntime(ctx, map[string]string{"scion.name": api.Slugify(opts.Name)})
	if err != nil {
		return true
	}
	// projectName is a slug, "global" or "unknown", never empty, so the
	// match is scoped: without a project ID it accepts no entry.
	for _, e := range entries {
		if matchAgentProject(e, projectName, scopeProjectID(projectID, opts.ProjectPath)) {
			return true
		}
	}
	return false
}

// ProvisionOwnerPrefix prefixes the owner a provision-only create records
// (RecordRunOwner) in place of a run (see Provision). It never
// equals a run ID the hub sends.
const ProvisionOwnerPrefix = "provision-"

// There is deliberately no getter for the profile, runtime or harness
// config recorded in agent-info.json: the agent home is writable by the
// agent, so those copies are display-only. The broker reads them from its
// own records instead (ProvisionedProfile, PersistedHarnessConfig).

func GetSavedPhase(agentName string, projectPath string) string {
	if info := getSavedAgentInfo(agentName, projectPath); info != nil {
		return info.Phase
	}
	return ""
}

func updateSavedAgentInfo(agentName string, projectPath string, update func(*api.AgentInfo)) error {
	projectDir, err := config.GetResolvedProjectDir(projectPath)
	if err != nil {
		return err
	}
	agentHome := config.GetAgentHomePath(projectDir, agentName)
	agentInfoPath := filepath.Join(agentHome, "agent-info.json")

	// If agent-info.json doesn't exist, we can't update it.
	// This might happen if provisioning failed or hasn't finished.
	// Checked before the lock too, so no lock file is left in a home
	// that has no agent-info.json.
	if _, err := os.Lstat(agentInfoPath); os.IsNotExist(err) {
		return nil
	}

	// Transitional (ptone/scion#4771): a runId an older broker left here
	// is copied into the host state file before this update drops it, and
	// it is dropped only once the host state file records a run. This
	// caller holds no hub project ID or shared-workspace flag, so the copy
	// is made only where the record's dir is the agent's own state dir
	// (config.ResolveAgentDir, holding a regular scion-agent.json, which a
	// shared-workspace agent's in-project dir never does). Otherwise, or
	// when the copy fails, the value is left in place for the legacy
	// fallback read; it is never written here.
	ownerTarget := RunOwnerTarget{ProjectPath: projectPath, AgentName: agentName}
	ownerRecorded, legacyRun, migrateErr := migrateLegacyRunOwner(ownerTarget, func(runID string) (bool, error) {
		agentDir := config.ResolveAgentDir(projectDir, agentName)
		if fi, err := os.Stat(filepath.Join(agentDir, "scion-agent.json")); err != nil || !fi.Mode().IsRegular() {
			return false, fmt.Errorf("%w: %s holds no scion-agent.json", errRunOwnerDirMismatch, agentDir)
		}
		return recordLegacyRunOwnerInAgentDir(ownerTarget, agentDir, runID)
	})
	if migrateErr != nil {
		// Expected on every update of such an agent until it next starts
		// (for example a hub-managed marker project, which this caller
		// cannot resolve without the hub project ID), so not a warning.
		slog.Debug("Did not copy the legacy agent-info.json run ID into the host state file; keeping it in agent-info.json",
			"agent", agentName, "error", migrateErr)
	}
	keepLegacyRun := legacyRun != "" && !ownerRecorded

	// The read, update and write run under the agent-info lock, so a
	// concurrent writer in the container (sciontool) or another host
	// process cannot lose this update or have its own lost (#4681). They
	// are confined to the agent home (updateHomeAgentInfo): a link at
	// agent-info.json or at a directory component is refused, never read
	// through or written through.
	return updateHomeAgentInfo(agentHome, true, func(data []byte) ([]byte, error) {
		var info api.AgentInfo
		if err := json.Unmarshal(data, &info); err != nil {
			return nil, err
		}

		update(&info)
		// The files-owner run lives in HostStateFile (ptone/scion#4771);
		// a runId left by an older broker is dropped once HostStateFile
		// records a run (see above), and otherwise left as it was read.
		if !keepLegacyRun || info.RunID != legacyRun {
			info.RunID = ""
		}

		return marshalAgentInfoKeepUnknown(data, &info)
	})
}

// ErrAgentInfoNotDurable marks a writeAgentInfoFile failure after the
// rename: the new content is in place, but syncing the parent directory
// failed, so the change may not survive a crash. Repeating the write is
// safe.
var ErrAgentInfoNotDurable = errors.New("agent file replaced but the change may not be durable")

// writeAgentInfoFile replaces path with data through a temp file in the
// same directory, syncing the contents before the rename and the parent
// directory after it. An error wrapping ErrAgentInfoNotDurable means the
// content was replaced but may not survive a crash; any other error means
// path was left untouched.
func writeAgentInfoFile(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}()

	if err := tmp.Chmod(mode); err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	// Flush the contents before the rename, so a crash cannot leave a
	// truncated file under the final name (#4821).
	if err := agentInfoFileSync(tmp); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	// Sync the parent directory so the rename itself survives a crash.
	dir := filepath.Dir(path)
	if err := syncAgentInfoDir(dir); err != nil {
		return fmt.Errorf("%w: sync directory %s: %w", ErrAgentInfoNotDurable, dir, err)
	}
	return nil
}

// Test seams for writeAgentInfoFile's disk syncs.
var (
	// agentInfoFileSync flushes the temp file's contents to disk.
	agentInfoFileSync = func(f *os.File) error { return f.Sync() }
	// agentInfoDirSync flushes the parent directory, opened by
	// syncAgentInfoDir, after the rename.
	agentInfoDirSync = func(d *os.File) error { return d.Sync() }
	// agentInfoDirOpen opens the parent directory for that sync.
	agentInfoDirOpen = openAgentInfoDir
)

// syncAgentInfoDir fsyncs dir, as pkg/config's syncDir does. Windows cannot
// fsync a directory, so it is a no-op there. A directory that cannot be
// opened, or whose filesystem reports directory fsync as unsupported
// (EINVAL, ENOTSUP, errors.ErrUnsupported), is skipped: the new content is
// already in place.
func syncAgentInfoDir(dir string) error {
	if goruntime.GOOS == "windows" {
		return nil
	}
	d, err := agentInfoDirOpen(dir)
	if err != nil {
		return nil
	}
	defer func() { _ = d.Close() }()
	if err := agentInfoDirSync(d); err != nil && !isDirSyncUnsupported(err) {
		return err
	}
	return nil
}

// isDirSyncUnsupported reports whether err is a filesystem saying it does
// not support fsync on a directory.
func isDirSyncUnsupported(err error) bool {
	return errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOTSUP) || errors.Is(err, errors.ErrUnsupported)
}

// provisionedWorktreeStateFile is the broker-owned file that persists the
// broker-provisioned worktree's repo root (see
// api.ContextWithProvisionedWorktreeRepoRoot). It lives directly in agentDir,
// a sibling of prompt.md and scion-agent.json — never in agentHome or the
// agent's workspace, which pkg/runtime/common.go bind-mounts read-write into
// the agent container. agentDir itself is not mounted for hub-native/broker
// agents. It can fall inside a read-write mount in some local, non-broker
// configurations (e.g. an explicit --workspace pointed at the project root);
// provision.ValidateWorktreeForBase is the backstop that applies regardless
// of where this file lives, so its correctness never depends on the storage
// location alone.
const provisionedWorktreeStateFile = "provisioned-worktree.json"

// provisionedWorktreeState is the on-disk shape of provisionedWorktreeStateFile.
type provisionedWorktreeState struct {
	RepoRoot string `json:"repoRoot"`
	// Source is how the record was made (repoRootSourceBroker,
	// repoRootSourceProvision or repoRootSourceBackfill). Each is written
	// only when agentDir is outside every mount of the agent. Source is used
	// by writeRepoRootRecord's idempotence check and by readRepoRootRecord
	// (write path); the start read path reconciles the record with the
	// derived root regardless of source.
	Source string `json:"source,omitempty"`
}

// agentOwnWorkspaceFile records, in agentDir, a workspace outside
// <agentDir>/workspace that provisioning gave the agent as its own checkout
// (an existing worktree of its branch it attached to). agentDir is
// broker-owned state, never inside an agent's writable mounts.
const agentOwnWorkspaceFile = "own-workspace.json"

type agentOwnWorkspaceState struct {
	Workspace string `json:"workspace"`
}

// writeAgentOwnWorkspace records workspace as the agent's own checkout.
func writeAgentOwnWorkspace(agentDir, workspace string) error {
	data, err := json.Marshal(agentOwnWorkspaceState{Workspace: workspace})
	if err != nil {
		return err
	}
	return writeAgentInfoFile(filepath.Join(agentDir, agentOwnWorkspaceFile), data, 0o644)
}

// removeAgentOwnWorkspace removes the record, if any.
func removeAgentOwnWorkspace(agentDir string) {
	if err := os.Remove(filepath.Join(agentDir, agentOwnWorkspaceFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		slog.Warn("Could not remove the attached-worktree record", "agent_dir", agentDir, "error", err)
	}
}

// readAgentOwnWorkspace returns the workspace writeAgentOwnWorkspace
// recorded, or "" when there is none or it does not parse.
func readAgentOwnWorkspace(agentDir string) string {
	data, err := os.ReadFile(filepath.Join(agentDir, agentOwnWorkspaceFile))
	if err != nil {
		return ""
	}
	var state agentOwnWorkspaceState
	if err := json.Unmarshal(data, &state); err != nil {
		return ""
	}
	return state.Workspace
}

// persistProvisionedWorktreeRepoRootIfValid validates ctxRepoRoot against
// workspace (via validatedWorktreeRepoRoot) and, only if it validates and
// differs from what is already on disk, persists it to agentDir's
// broker-owned state file. A no-op when ctxRepoRoot is empty or fails to
// validate.
//
// workspace must be passed in its original, as-given form — the same
// spelling the caller received it in, not a form resolved ahead of this
// call; validatedWorktreeRepoRoot applies its own resolution internally.
// run.go's Start must pass the value effectiveWorkspace held before calling
// runtime.ValidateWorkspaceSource, not the resolved value that call
// produces — the two calls run.go makes to validatedWorktreeRepoRoot (its
// own RunConfig.RepoRoot resolution and this persistence gate) only agree
// with each other when both are given the same pre-resolution spelling.
//
// This is the single persistence gate shared by every call site that can be
// the first to see a fresh ctx signal for a given dispatch:
//   - ProvisionAgent, for a fresh create (via GetAgent, for
//     Manager.Provision/Manager.Start's normal first-provision path) — the
//     hub's provision-only flow provisions without ever calling Start in the
//     same dispatch, so this is the only chance to record the value there.
//     Reprovision is clone-per-agent only today, so it never carries this
//     signal; if it gains worktree support, the persist in ProvisionAgent
//     already covers it, since Reprovision also calls ProvisionAgent
//     directly.
//   - run.go's Start, for the case ProvisionAgent never runs at all: GetAgent
//     skips it when the agent directory already exists on disk (e.g. a
//     leftover from a deleted hub agent recreated under the same name).
//
// A write failure only means a later resume has no broker record;
// see writeRepoRootRecord (the production writer, which also applies the
// agentDir-unmounted check).
func persistProvisionedWorktreeRepoRootIfValid(agentDir, ctxRepoRoot, workspace, runtimeName string, volumes []api.VolumeMount) {
	if ctxRepoRoot == "" || validatedWorktreeRepoRoot(ctxRepoRoot, workspace) != ctxRepoRoot {
		return
	}
	if err := writeRepoRootRecord(agentDir, ctxRepoRoot, repoRootSourceBroker, agentMountSources(workspace, ctxRepoRoot, runtimeName, volumes)); err != nil {
		util.Debugf("persistProvisionedWorktreeRepoRootIfValid: not persisted for %s: %v", agentDir, err)
	}
}

func applyAgentConfigUpdate(info *api.AgentInfo, status, runtime, profile string) {
	if status != "" {
		info.Phase = status
		// Clear stale pre-suspend Activity and InitRunID on Start/Resume
		// (pre-run phase is starting or running) so broker heartbeats cannot
		// promote a previous run's activity before sciontool init runs
		// (ptone/scion#10319). NOTE: keying this clear on the phase value is
		// safe only because AgentManager.Start is the sole caller passing
		// starting/running (and returns early when the agent is already
		// running); do not call UpdateAgentConfig with starting/running on a
		// live running agent.
		if status == string(state.PhaseStarting) || status == string(state.PhaseRunning) {
			info.Activity = ""
			info.InitRunID = ""
		}
	}
	if runtime != "" {
		info.Runtime = runtime
	}
	if profile != "" {
		info.Profile = profile
	}
}

func UpdateAgentConfig(agentName string, projectPath string, status string, runtime string, profile string) error {
	return updateSavedAgentInfo(agentName, projectPath, func(info *api.AgentInfo) {
		applyAgentConfigUpdate(info, status, runtime, profile)
	})
}

func updateAgentInfoBeforeRun(agentName, projectPath, status, runtime, profile, model, templateContentHash, harnessConfigContentHash string) error {
	return updateSavedAgentInfo(agentName, projectPath, func(info *api.AgentInfo) {
		applyAgentConfigUpdate(info, status, runtime, profile)
		if model != "" {
			info.Model = model
		}
		if templateContentHash != "" {
			info.TemplateContentHash = templateContentHash
		}
		if harnessConfigContentHash != "" {
			info.HarnessConfigContentHash = harnessConfigContentHash
		}
	})
}

// afterAdvanceRead, when set (tests only), runs in advanceAgentPhase between
// its first read of agent-info.json and the locked update, so a test can
// change the phase in that gap.
var afterAdvanceRead func()

// advanceAgentPhase sets the agent-info.json phase to "to" only while it is
// still "from" (compare-and-set), so a phase another writer recorded in the
// meantime, such as a stop or soft-delete mark, is kept. It reads the file
// first and writes nothing unless the phase matches, because an update
// through updateSavedAgentInfo always rewrites the file; the update then
// checks "from" again under the agent-info lock. A missing file is left
// missing. Best effort: a failure is logged, not returned.
func advanceAgentPhase(agentName, projectPath, from, to string) {
	info := getSavedAgentInfo(agentName, projectPath)
	if info == nil {
		slog.Debug("Start: agent-info.json is missing or unreadable after the runtime launch; not advancing the phase",
			"agent", agentName, "from", from, "to", to)
		return
	}
	if info.Phase != from {
		slog.Debug("Start: agent phase changed during the runtime launch; not advancing it",
			"agent", agentName, "want", from, "phase", info.Phase, "to", to)
		return
	}
	if afterAdvanceRead != nil {
		afterAdvanceRead()
	}
	if err := updateSavedAgentInfo(agentName, projectPath, func(cur *api.AgentInfo) {
		if cur.Phase == from {
			cur.Phase = to
			cur.Activity = ""
			cur.InitRunID = ""
		}
	}); err != nil {
		slog.Warn("Start: failed to record the agent phase after the runtime launch; list may show a stale phase",
			"agent", agentName, "phase", to, "error", err)
	}
}

// MarkAgentSoftDeleted sets Phase "deleted" and, when deletedAt is not
// zero, DeletedAt in one locked update of agent-info.json, so a concurrent
// writer never sees or keeps only half of the soft-delete mark.
func MarkAgentSoftDeleted(agentName string, projectPath string, deletedAt time.Time) error {
	return updateSavedAgentInfo(agentName, projectPath, func(info *api.AgentInfo) {
		info.Phase = softDeletedPhase
		if !deletedAt.IsZero() {
			info.DeletedAt = deletedAt
		}
	})
}

// UpdateAgentDeletedAt writes the deletedAt timestamp to agent-info.json.
func UpdateAgentDeletedAt(agentName string, projectPath string, deletedAt time.Time) error {
	return updateSavedAgentInfo(agentName, projectPath, func(info *api.AgentInfo) {
		info.DeletedAt = deletedAt
	})
}

// handleAgentDirWithoutConfigGuarded deals with an agent directory that exists but
// holds no scion-agent config file (ptone/scion#4438). Such a dir is either
// left by a provisioning attempt that failed before writing
// scion-agent.json, or belongs to an agent created before scion-agent.json
// existed. It is a no-op when agentDir does not exist or has a config file.
//
//   - A populated home (non-empty home/, either agentHome or agentDir/home),
//     or a home that cannot be read, is never removed: the call returns an
//     error wrapping config.ErrAgentStateConflict. The error text names no
//     host path.
//   - A dir with no home state whose in-dir workspace may hold work is
//     never removed: the call returns an error wrapping
//     config.ErrAgentStateConflict (ptone/scion#4460). See
//     worktreeMayHoldWork; only worktrees that belong to the project
//     repository are inspected, and anything else that may hold data, or
//     cannot be checked, is kept.
//   - A dir kept for its workspace records when and why in a marker file;
//     once the soft-delete retention window has passed, it is removed
//     without inspecting the workspace (ptone/scion#4742, see
//     kept_agent_dir.go).
//   - Any other dir with no home state is stale: it is removed, with git's
//     entry for its own worktree, so the caller re-provisions it.
//
// Every removal passes the agent files guard g (GetAgent passes the
// project's guard, projectAgentFilesGuard).
func handleAgentDirWithoutConfigGuarded(g *agentFilesGuard, agentName, agentDir, agentHome, agentWorkspace string) error {
	if _, err := os.Stat(agentDir); err != nil {
		return nil
	}
	switch config.AgentConfigEntryState(agentDir) {
	case config.AgentConfigRegular:
		return nil
	case config.AgentConfigRefused:
		// A config entry that is a symbolic link (dangling or not), a hard
		// link or not a regular file is present, not absent: nothing is
		// written, removed or re-provisioned because of it.
		return fmt.Errorf("%w: agent %q state directory kept: its scion-agent config file is not a plain regular file; replace it with a regular file, or delete and re-create the agent", config.ErrAgentStateConflict, agentName)
	}

	homes := []string{agentHome}
	if inDir := filepath.Join(agentDir, "home"); filepath.Clean(inDir) != filepath.Clean(agentHome) {
		homes = append(homes, inDir)
	}
	populatedHome := ""
	for _, h := range homes {
		has, err := dirHasEntries(h)
		if err != nil {
			// Fail closed: a home that cannot be read may hold data.
			slog.Warn("GetAgent: agent home could not be read; keeping the agent directory",
				"agent", agentName, "agent_dir", agentDir, "home", h, "error", err)
			return fmt.Errorf("%w: agent %q state directory kept: could not read the agent's home; check its permissions, or delete and re-create the agent to reset it", config.ErrAgentStateConflict, agentName)
		}
		if has {
			populatedHome = h
			break
		}
	}

	if populatedHome != "" {
		slog.Warn("GetAgent: agent directory has home data but no config file; keeping it",
			"agent", agentName, "agent_dir", agentDir, "home", populatedHome)
		return fmt.Errorf("%w: agent %q state directory kept: it has home data but no config file; delete and re-create the agent to reset it", config.ErrAgentStateConflict, agentName)
	}

	// A directory kept earlier (see recordKeptAgentDir) whose soft-delete
	// retention window has passed is removed without inspecting its
	// workspace, and the caller re-provisions it (ptone/scion#4742).
	if hasKeptAgentDirMarker(agentDir) {
		if retention := keptAgentDirRetention(); retention > 0 && purgeExpiredKeptAgentDirGuarded(g, agentName, agentDir, agentHome, retention) {
			return nil
		}
	}

	// No home state, but the in-dir workspace may still hold work
	// (ptone/scion#4460). Keep the dir when it does, or when that cannot be
	// checked. A shared-workspace agent has no workspace path, but its state
	// dir can be the one an earlier worktree-per-agent life used, so the
	// in-dir workspace/ is checked too (ptone/scion#4526). The entry
	// removal below gets the original path, so an empty one removes
	// nothing, except for a clean leftover worktree that git inspected as
	// one of the project repository's: its entry is removed through its
	// in-dir path, whose parent is agentDir, so the repository resolves
	// from the agent dir and never from the process's current directory
	// (ptone/scion#4511). Otherwise the project repository would keep the
	// removed worktree registered, and its branch would stay "in use" until
	// its entry was removed by hand.
	inDirWorkspace := agentWorkspace
	if inDirWorkspace == "" {
		inDirWorkspace = filepath.Join(agentDir, "workspace")
	}
	entryPath := agentWorkspace
	if pathWithin(inDirWorkspace, agentDir) {
		hasWork, inspected, err := worktreeMayHoldWork(agentDir, inDirWorkspace)
		if err != nil {
			slog.Warn("GetAgent: agent workspace could not be checked for uncommitted work; keeping the agent directory",
				"agent", agentName, "agent_dir", agentDir, "workspace", inDirWorkspace, "error", err)
			recordKeptAgentDir(agentName, agentDir, keptReasonWorkspaceCheckFailed)
			return fmt.Errorf("%w: agent %q state directory kept: could not check the agent's workspace for uncommitted work; check its ownership and permissions, or delete and re-create the agent to reset it", config.ErrAgentStateConflict, agentName)
		}
		if hasWork {
			slog.Warn("GetAgent: agent directory has no config file but its workspace may hold work; keeping it",
				"agent", agentName, "agent_dir", agentDir, "workspace", inDirWorkspace)
			recordKeptAgentDir(agentName, agentDir, keptReasonWorkspaceMayHoldWork)
			return fmt.Errorf("%w: agent %q state directory kept: its workspace may hold work (files, uncommitted changes, a standalone clone, or commits on no branch); save it, or delete and re-create the agent to reset it", config.ErrAgentStateConflict, agentName)
		}
		if entryPath == "" && inspected {
			entryPath = inDirWorkspace
		}
	}

	slog.Info("GetAgent: stale agent directory (no config file, no home state); removing it",
		"agent", agentName, "agent_dir", agentDir)
	if err := removeAgentDirGuarded(g, agentDir, entryPath); err != nil {
		return fmt.Errorf("%w: agent %q state directory kept: %w", config.ErrAgentStateConflict, agentName, err)
	}
	return nil
}

// worktreeMayHoldWork reports whether the workspace ws inside agentDir
// holds work that removing it would lose, and whether git inspected it. A
// missing ws, or an empty directory with no .git entry, holds none. Only a
// worktree that belongs to the project repository (the repository holding
// agentDir) is inspected with git; anything else that may hold data reports
// true without running git:
//
//   - a ws that is not a plain directory, or a non-empty one with no .git;
//   - a .git directory (a standalone clone: removing it would delete its
//     local branches and stash) or any .git entry that is not a regular
//     file;
//   - a .git pointer file whose worktree metadata does not point back to
//     the project repository (see projectWorktreeOf).
//
// A worktree whose admin dir has any entry an idle worktree does not have
// (see idleWorktreeAdminEntries: for example a lock, or an in-progress
// rebase, merge, cherry-pick, revert, sequencer or bisect, whose state can
// hold work such as a rebase autostash), or a per-worktree ref under
// refs/, or any worktree while the project repository has per-worktree
// config on (extensions.worktreeConfig), also reports true without running
// git. Worktrees with submodules are always
// kept: a gitlink entry in the index reports true before git status runs,
// because status would read each submodule's own repository metadata, and
// only worktree metadata that points back to the project repository is
// trusted.
//
// For a worktree of the project repository, work is an uncommitted or
// untracked change, any index entry with the assume-unchanged or
// skip-worktree bit (git status does not report edits to those files), or
// a HEAD that is not on a branch (detached, or a symbolic ref outside
// refs/heads/) whose commit no branch or remote ref reaches. A worktree on
// a named branch is fine for the detached-HEAD check: removing the
// directory does not delete the branch, which lives in the project
// repository, so its commits stay reachable. Any failure, including a git
// command that exceeds worktreeGitTimeout, is returned, and callers must
// treat it as "may hold work".
//
// Deliberate exceptions to "keep when unsure", for a clean worktree of the
// project repository that is removed:
//
//   - Files ignored by any .gitignore inside the workspace (tracked or
//     untracked, including one that ignores itself) or by the repository's
//     info/exclude (for example .env, local config, build outputs) are not
//     reported by git status and are removed with the worktree. Keeping on
//     them would make almost every used worktree a permanent conflict
//     (node_modules, dist and similar). A global excludes file is not
//     applied, so it cannot hide an untracked file. The number of ignored
//     status entries (a fully ignored directory counts once) and a few
//     paths are logged at Warn before the removal.
//   - The idle per-worktree admin state goes with the entry removal: the HEAD
//     reflog, ORIG_HEAD, FETCH_HEAD and AUTO_MERGE. Commits reachable only
//     from them are lost.
func worktreeMayHoldWork(agentDir, ws string) (hasWork, inspected bool, err error) {
	info, err := os.Lstat(ws)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, false, nil
		}
		return false, false, err
	}
	if !info.IsDir() {
		return true, false, nil
	}
	gitInfo, err := os.Lstat(filepath.Join(ws, ".git"))
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return false, false, err
		}
		has, err := dirHasEntries(ws)
		if err != nil {
			return false, false, err
		}
		return has, false, nil
	}
	if !gitInfo.Mode().IsRegular() {
		return true, false, nil
	}
	wt, ok := projectWorktreeOf(agentDir, ws)
	if !ok {
		return true, false, nil
	}
	// An entry an idle worktree does not have (an in-progress operation, a
	// lock, a per-worktree ref) may hold work git status does not report.
	idle, err := worktreeAdminDirIdle(wt.gitDir)
	if err != nil {
		return false, false, err
	}
	if !idle {
		return true, false, nil
	}
	defer func() {
		if err == nil && inspected && !hasWork {
			warnIgnoredFiles(wt)
		}
	}()
	// With per-worktree config on, git would read a config.worktree in the
	// gitdir, which projectWorktreeOf only checked before git starts.
	on, err := worktreeConfigEnabled(wt.commonDir)
	if err != nil {
		return false, false, err
	}
	if on {
		return true, false, nil
	}

	// Only trust worktree metadata that points back to the project
	// repository: git status would read each submodule's own repository,
	// so a worktree with a gitlink entry is kept before status runs.
	// Listing the index does not descend into submodules.
	staged, err := runWorktreeGit(wt, "ls-files", "-s", "-z")
	if err != nil {
		return false, true, fmt.Errorf("git ls-files: %w", err)
	}
	if hasGitlinkEntries(staged) {
		return true, true, nil
	}

	status, err := runWorktreeGit(wt, "status", "--porcelain", "--untracked-files=normal", "--ignore-submodules=dirty")
	if err != nil {
		return false, true, fmt.Errorf("git status: %w", err)
	}
	if strings.TrimSpace(status) != "" {
		return true, true, nil
	}
	// git status does not report edits to files with the assume-unchanged
	// or skip-worktree index bit, so a clean status cannot be trusted when
	// any entry has one.
	entries, err := runWorktreeGit(wt, "ls-files", "-v", "-z")
	if err != nil {
		return false, true, fmt.Errorf("git ls-files: %w", err)
	}
	if hasHiddenIndexEntries(entries) {
		return true, true, nil
	}

	// symbolic-ref -q exits 1 with no output for a detached HEAD. A
	// symbolic ref outside refs/heads/ (for example refs/worktree/x) is not
	// a branch, so it gets the same reachability check as a detached HEAD.
	head, err := runWorktreeGit(wt, "symbolic-ref", "-q", "HEAD")
	if err == nil {
		if strings.HasPrefix(strings.TrimSpace(head), "refs/heads/") {
			return false, true, nil
		}
	} else {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
			return false, true, fmt.Errorf("git symbolic-ref: %w", err)
		}
	}
	refs, err := runWorktreeGit(wt, "for-each-ref", "--count=1", "--contains", "HEAD", "--format=%(refname)", "refs/heads/", "refs/remotes/")
	if err != nil {
		return false, true, fmt.Errorf("git for-each-ref: %w", err)
	}
	return strings.TrimSpace(refs) == "", true, nil
}

// idleWorktreeAdminEntries are the entries the admin dir of an idle linked
// worktree (<common dir>/worktrees/<id>) has. Observed with git 2.56 after
// worktree add, commit, switch, fetch, merge, reset, rebase and stash
// push/pop; see also git-worktree(1) DETAILS and REFS, and
// gitrepository-layout(5) worktrees/<id>/. Anything else, for example
// locked, config.worktree, rebase-merge, rebase-apply, MERGE_HEAD,
// CHERRY_PICK_HEAD, REVERT_HEAD, sequencer or BISECT_LOG, is not idle.
var idleWorktreeAdminEntries = map[string]bool{
	"HEAD":           true,
	"ORIG_HEAD":      true,
	"FETCH_HEAD":     true,
	"AUTO_MERGE":     true,
	"COMMIT_EDITMSG": true,
	"commondir":      true,
	"gitdir":         true,
	"index":          true,
	"logs":           true,
	"refs":           true,
}

// worktreeAdminDirIdle reports whether the worktree admin dir gitDir has
// only idleWorktreeAdminEntries, and whether its refs/ directory, which
// holds the per-worktree refs (refs/bisect, refs/worktree,
// refs/rewritten), has no entry other than directories. It reads the
// filesystem only. A read failure is returned.
func worktreeAdminDirIdle(gitDir string) (bool, error) {
	entries, err := os.ReadDir(gitDir)
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		if !idleWorktreeAdminEntries[e.Name()] {
			return false, nil
		}
	}
	idle := true
	err = filepath.WalkDir(filepath.Join(gitDir, "refs"), func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			idle = false
			return filepath.SkipAll
		}
		return nil
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	return idle, nil
}

// warnIgnoredFiles logs, at Warn, how many ignored git status entries the
// clean worktree wt has and a few of their paths, because they are removed
// with it. The count is of entries, not files: a fully ignored directory is
// one entry however many files it holds. It changes nothing; a failure is
// logged too.
func warnIgnoredFiles(wt projectWorktree) {
	out, err := runWorktreeGit(wt, "status", "--porcelain", "-z", "--untracked-files=normal", "--ignored=matching")
	if err != nil {
		slog.Warn("GetAgent: could not list the ignored files of a clean stale agent workspace before removing it",
			"workspace", wt.workTree, "error", err)
		return
	}
	var ignored []string
	for _, entry := range strings.Split(out, "\x00") {
		if p, ok := strings.CutPrefix(entry, "!! "); ok {
			ignored = append(ignored, p)
		}
	}
	if len(ignored) == 0 {
		return
	}
	sample := ignored
	if len(sample) > 5 {
		sample = sample[:5]
	}
	slog.Warn("GetAgent: clean stale agent workspace has ignored files; they are removed with it",
		"workspace", wt.workTree, "ignored_entries", len(ignored), "ignored_sample", sample)
}

// hasHiddenIndexEntries reports whether NUL-separated git ls-files -v
// output has an entry whose tag is lowercase (assume-unchanged) or 'S'
// (skip-worktree).
func hasHiddenIndexEntries(lsFiles string) bool {
	for _, entry := range strings.Split(lsFiles, "\x00") {
		if entry == "" {
			continue
		}
		if tag := entry[0]; tag == 'S' || (tag >= 'a' && tag <= 'z') {
			return true
		}
	}
	return false
}

// hasGitlinkEntries reports whether NUL-separated git ls-files -s output
// has an entry with mode 160000 (a submodule).
func hasGitlinkEntries(lsFiles string) bool {
	for _, entry := range strings.Split(lsFiles, "\x00") {
		if strings.HasPrefix(entry, "160000 ") {
			return true
		}
	}
	return false
}

// worktreeConfigEnabled reports whether the project repository's config
// file in commonDir turns on extensions.worktreeConfig. git reads only that
// file (no includes, no system or global config), with the same scrubbed
// environment as worktreeGit. A value git cannot read as a boolean, or any
// other failure, is returned as an error.
func worktreeConfigEnabled(commonDir string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), worktreeGitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "config", "--file", filepath.Join(commonDir, "config"), "--type=bool", "--get", "extensions.worktreeConfig")
	cmd.WaitDelay = 5 * time.Second
	cmd.Dir = commonDir
	cmd.Env = worktreeGitEnv()
	out, err := cmd.Output()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return false, fmt.Errorf("git config: %w", ctxErr)
	}
	if err != nil {
		// --get exits 1 when the key is not set.
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return false, nil
		}
		return false, fmt.Errorf("git config: %w", err)
	}
	switch strings.TrimSpace(string(out)) {
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return false, fmt.Errorf("git config: unexpected value %q", strings.TrimSpace(string(out)))
	}
}

// projectWorktree names a worktree of the project repository by its
// resolved paths: the work tree, its per-worktree gitdir under
// <commonDir>/worktrees/, and the project repository's common git dir.
type projectWorktree struct {
	workTree  string
	gitDir    string
	commonDir string
}

// projectWorktreeOf reports whether ws is a worktree of the project
// repository, the repository holding agentDir, and returns its resolved
// paths. It reads the filesystem only and runs no git. It only trusts
// worktree metadata that points back to the project repository; all paths
// are compared after resolving symlinks, and all of these must hold:
//
//   - the .git pointer file in ws names a gitdir that is a direct child of
//     the project repository's <common dir>/worktrees/;
//   - that gitdir's commondir file exists and names exactly the project
//     repository's common dir;
//   - that gitdir has no config.worktree file;
//   - that gitdir's gitdir file names ws/.git.
//
// Anything else, including a project repository that cannot be found or a
// path that cannot be resolved, reports false.
func projectWorktreeOf(agentDir, ws string) (projectWorktree, bool) {
	common, ok := projectRepoCommonDir(filepath.Dir(filepath.Clean(agentDir)))
	if !ok {
		return projectWorktree{}, false
	}
	commonDir, err := filepath.EvalSymlinks(common)
	if err != nil {
		return projectWorktree{}, false
	}
	workTree, err := filepath.EvalSymlinks(ws)
	if err != nil {
		return projectWorktree{}, false
	}
	dotGit := filepath.Join(workTree, ".git")
	pointer, ok := readGitdirPointer(dotGit)
	if !ok {
		return projectWorktree{}, false
	}
	gitDir, err := filepath.EvalSymlinks(pointer)
	if err != nil {
		return projectWorktree{}, false
	}
	name := filepath.Base(gitDir)
	if filepath.Dir(gitDir) != filepath.Join(commonDir, "worktrees") || name == "." || name == ".." || name == string(filepath.Separator) {
		return projectWorktree{}, false
	}
	if target, ok := readPathFile(filepath.Join(gitDir, "commondir"), gitDir); !ok || target != commonDir {
		return projectWorktree{}, false
	}
	if _, err := os.Lstat(filepath.Join(gitDir, "config.worktree")); !errors.Is(err, fs.ErrNotExist) {
		return projectWorktree{}, false
	}
	if target, ok := readPathFile(filepath.Join(gitDir, "gitdir"), gitDir); !ok || target != dotGit {
		return projectWorktree{}, false
	}
	return projectWorktree{workTree: workTree, gitDir: gitDir, commonDir: commonDir}, true
}

// readPathFile reads a git admin file that holds a single path (commondir,
// gitdir), resolves it against base when relative, and returns it with
// symlinks resolved.
func readPathFile(path, base string) (string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, 4096))
	if err != nil {
		return "", false
	}
	line, _, _ := strings.Cut(string(data), "\n")
	p := strings.TrimSpace(strings.TrimRight(line, "\r"))
	if p == "" {
		return "", false
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(base, p)
	}
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", false
	}
	return resolved, true
}

// projectRepoCommonDir walks up from dir to the nearest .git entry and
// returns that repository's common git dir: the .git directory itself, or,
// for a .git pointer file (a project checked out in a linked worktree), the
// directory its gitdir's commondir file names. It reads the filesystem
// only.
func projectRepoCommonDir(dir string) (string, bool) {
	for {
		dotGit := filepath.Join(dir, ".git")
		if info, err := os.Lstat(dotGit); err == nil {
			if info.IsDir() {
				return dotGit, true
			}
			if !info.Mode().IsRegular() {
				return "", false
			}
			gitdir, ok := readGitdirPointer(dotGit)
			if !ok {
				return "", false
			}
			data, err := os.ReadFile(filepath.Join(gitdir, "commondir"))
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return gitdir, true
				}
				return "", false
			}
			common := strings.TrimSpace(string(data))
			if common == "" {
				return "", false
			}
			if !filepath.IsAbs(common) {
				common = filepath.Join(gitdir, common)
			}
			return filepath.Clean(common), true
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", false
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		dir = parent
	}
}

// readGitdirPointer parses a .git pointer file ("gitdir: <path>") and
// returns the gitdir it names, resolved against the file's directory when
// relative.
func readGitdirPointer(path string) (string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, 4096))
	if err != nil {
		return "", false
	}
	line, _, _ := strings.Cut(string(data), "\n")
	gitdir, ok := strings.CutPrefix(strings.TrimRight(line, "\r"), "gitdir: ")
	gitdir = strings.TrimSpace(gitdir)
	if !ok || gitdir == "" {
		return "", false
	}
	if !filepath.IsAbs(gitdir) {
		gitdir = filepath.Join(filepath.Dir(path), gitdir)
	}
	return filepath.Clean(gitdir), true
}

// runWorktreeGit runs git in a worktree of the project repository. Tests
// replace it to observe whether git ran.
var runWorktreeGit = worktreeGit

// worktreeGitTimeout bounds each git command worktreeGit runs. A command
// that exceeds it fails, so the workspace counts as "may hold work".
var worktreeGitTimeout = 30 * time.Second

// worktreeGit runs git in the worktree wt with a fixed locale, with the
// file-system monitor and the untracked cache off, with only the ignore
// rules inside the repository and workspace (no global excludes file), within
// worktreeGitTimeout, and without GIT_* variables from the process
// environment, so the answer does not depend on how the process was
// started. GIT_DIR, GIT_COMMON_DIR and GIT_WORK_TREE are pinned to the paths
// projectWorktreeOf checked, so git does not follow the worktree's own
// metadata files again when it runs, mirroring the pin in
// provision.SafeGitCommand.
func worktreeGit(wt projectWorktree, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), worktreeGitTimeout)
	defer cancel()
	// util.HostGitCommand adds no repository hooks, no file-system monitor
	// and no repository-defined filter commands: the agent can write this
	// worktree's git files.
	cmd, err := util.HostGitCommand(ctx, wt.workTree, util.HostGitOptions{
		Policy:              util.RepoPolicyLinked,
		AllowedWorktreePath: wt.workTree,
		Config: []string{
			"core.untrackedCache=false",
			"core.excludesFile=" + os.DevNull,
		},
		Env: append(worktreeGitEnv(),
			"GIT_DIR="+wt.gitDir,
			"GIT_COMMON_DIR="+wt.commonDir,
			"GIT_WORK_TREE="+wt.workTree,
		),
	}, args...)
	if err != nil {
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	cmd.WaitDelay = 5 * time.Second
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), ctxErr)
	}
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return "", fmt.Errorf("%w: %s", err, msg)
		}
		return "", err
	}
	// git status warns on stderr and still exits 0 when it skips a
	// directory it cannot read, so its output would be incomplete.
	if len(args) > 0 && args[0] == "status" {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return "", fmt.Errorf("git status wrote to stderr: %s", msg)
		}
	}
	return string(out), nil
}

// worktreeGitEnv returns the process environment without GIT_* variables
// (other than GIT_CONFIG_NOSYSTEM and GIT_CONFIG_GLOBAL) and with LC_ALL=C.
func worktreeGitEnv() []string {
	env := make([]string, 0, len(os.Environ())+4)
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch {
		case k == "GIT_CONFIG_NOSYSTEM" || k == "GIT_CONFIG_GLOBAL":
			// These only choose which system and global config files git
			// reads, as for any git the process runs; they add no
			// repository settings. Keeping them lets tests skip the host's
			// system config.
		case strings.HasPrefix(k, "GIT_") || k == "LC_ALL":
			continue
		}
		env = append(env, kv)
	}
	return append(env, "LC_ALL=C")
}

// removeAgentDirGuarded removes agentDir, once the guard g allows it,
// confined to the verified agent files root via os.Root, and returns the
// guard's refusal otherwise.
func removeAgentDirGuarded(g *agentFilesGuard, agentDir, agentWorkspace string) error {
	if _, err := g.check(agentDir); err != nil {
		return err
	}
	// The agent's scion-agent.json goes first (a link is removed, never
	// followed): a removal that then fails part-way leaves a directory the
	// legacy agent look-up (config.LegacySharedProjectAgentDir) no longer
	// recognises as the agent's.
	_ = g.removeAllLeaf(filepath.Join(agentDir, "scion-agent.json"))
	if err := g.removeAll(agentDir); errors.Is(err, ErrAgentFilesDeleteRefused) {
		return err
	}
	removeWorkspaceWorktreeEntry(agentWorkspace)
	return nil
}

// removeCheckedAgentDir removes agentDir, a path the agent files guard
// already allowed, confined to its parent directory via os.Root, and then
// git's entry for the worktree at agentWorkspace, so git forgets a worktree
// that pointed into the removed directory and a later provision can recreate
// it. agentWorkspace is the path git registered the worktree under, which can
// differ from a path inside agentDir (agentDir may have been moved before
// removal). An empty agentWorkspace (a shared-workspace agent, or a directory
// with no worktree of its own) removes no entry.
func removeCheckedAgentDir(agentDir, agentWorkspace string) {
	clean := filepath.Clean(agentDir)
	parent := filepath.Dir(clean)
	base := filepath.Base(clean)
	if parent != clean && base != "" && base != "." && base != ".." {
		// The agent's scion-agent.json goes first (a link is removed, never
		// followed): a removal that then fails part-way leaves a directory the
		// legacy agent look-up (config.LegacySharedProjectAgentDir) no longer
		// recognises as the agent's.
		_ = removeAllInRoot(parent, filepath.Join(base, "scion-agent.json"), true)
		_ = removeAllInRoot(parent, base, true)
	}
	removeWorkspaceWorktreeEntry(agentWorkspace)
}

// removeWorkspaceWorktreeEntry removes git's entry for the worktree at
// agentWorkspace from the repository holding it, once its directory is
// gone. Only that one entry is touched: a repository-wide prune would also
// drop the entries of other agents' worktrees whose directories this
// process cannot see (ptone/scion#5071). An empty agentWorkspace (a
// shared-workspace agent) has no worktree of its own, so nothing is done:
// resolving the repository from an empty path would pick the process's
// current directory, which is unrelated to the agent (ptone/scion#4511).
// Failures are logged; there is no fallback.
func removeWorkspaceWorktreeEntry(agentWorkspace string) {
	if agentWorkspace == "" {
		return
	}
	root, err := util.RepoRootDir(filepath.Dir(agentWorkspace))
	if err != nil {
		return
	}
	if err := util.RemoveWorktreeEntryIn(root, agentWorkspace); err != nil {
		slog.Warn("could not remove the worktree entry", "path", agentWorkspace, "error", err)
	}
}

// branchToDelete returns branch when removeBranch is set and "" otherwise:
// the branch util.RemoveWorktree is asked to delete. The branch always comes
// from the caller (the sharer marker, or the agent's own branch name), never
// from the worktree.
func branchToDelete(removeBranch bool, branch string) string {
	if !removeBranch {
		return ""
	}
	return branch
}

// claimAgentHome is claimDir for ProvisionAgent's agent home; a variable
// so a test can make the home claim fail.
var claimAgentHome = claimDir

// ensureAgentStateDir creates dir through scionfs under PolicyPrivateState
// when dir lies inside the global scion directory, falling back to
// os.MkdirAll(dir, 0o755) for paths outside it (such as linked repo trees).
func ensureAgentStateDir(dir string) error {
	if handled, err := config.EnsurePrivateStateDir(dir, 0o755); handled {
		return err
	}
	return os.MkdirAll(dir, 0o755)
}

// claimDir creates dir with os.Mkdir and reports whether this call created
// it. A dir that already exists is not an error and reports false.
func claimDir(dir string) (bool, error) {
	err := os.Mkdir(dir, 0755)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, fs.ErrExist) {
		return false, nil
	}
	return false, err
}

// pathWithin reports whether path is dir or lies under it.
func pathWithin(path, dir string) bool {
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(path))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// dirHasEntries reports whether path is a directory with at least one entry.
// A missing path has no entries. Any other error is returned, and callers
// must treat it as "may hold data".
func dirHasEntries(path string) (bool, error) {
	entries, err := os.ReadDir(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return len(entries) > 0, nil
}

// readStoredAgentRecord returns the agent-info.json in agentHome (the home
// GetAgent reads it from) if it parses and names a template or
// harness-config, or nil otherwise.
func readStoredAgentRecord(agentHome string) *api.AgentInfo {
	data, err := readHomeAgentInfo(agentHome)
	if err != nil {
		return nil
	}
	var info api.AgentInfo
	if err := json.Unmarshal(data, &info); err != nil {
		return nil
	}
	if info.Template == "" && info.HarnessConfig == "" {
		return nil
	}
	return &info
}

// shellFreshProvisionConfig reports whether either the incoming create request
// or the existing on-disk agent metadata names the reserved "shell" harness
// config. Only regular scion-agent.json files are read (symlinks are left for
// handleAgentDirWithoutConfigGuarded to refuse).
func shellFreshProvisionConfig(agentDir, agentHome, harnessConfig string, inlineConfig []*api.ScionConfig) bool {
	if harnessConfig == config.ShellHarnessConfigName {
		return true
	}
	if len(inlineConfig) > 0 && inlineConfig[0] != nil {
		ic := inlineConfig[0]
		if ic.HarnessConfig == config.ShellHarnessConfigName ||
			ic.Harness == config.ShellHarnessConfigName ||
			ic.DefaultHarnessConfig == config.ShellHarnessConfigName {
			return true
		}
	}
	if config.AgentConfigEntryState(agentDir) == config.AgentConfigRegular {
		if persisted, err := (&config.Template{Path: agentDir}).LoadConfig(); err == nil && persisted != nil {
			if persisted.HarnessConfig == config.ShellHarnessConfigName ||
				persisted.Harness == config.ShellHarnessConfigName ||
				persisted.DefaultHarnessConfig == config.ShellHarnessConfigName {
				return true
			}
		}
	}
	if info := readStoredAgentRecord(agentHome); info != nil {
		if info.HarnessConfig == config.ShellHarnessConfigName || info.Harness == config.ShellHarnessConfigName {
			return true
		}
	}
	return false
}

// wipeShellHomeOnFreshProvisionGuarded clears any populated agent home when a
// fresh-provision create targets an existing agent directory whose requested or
// recorded harness config is "shell" (ptone/scion#8812 §3.4 I1/S8). This closes
// the delete-and-recreate credential takeover path (including after an
// offline-broker force-delete). Fails closed with config.ErrAgentStateConflict
// if the home cannot be inspected or safely wiped.
func wipeShellHomeOnFreshProvisionGuarded(g *agentFilesGuard, agentName, agentDir, agentHome string) error {
	homes := []string{agentHome}
	if inDir := filepath.Join(agentDir, "home"); filepath.Clean(inDir) != filepath.Clean(agentHome) {
		homes = append(homes, inDir)
	}
	for _, h := range homes {
		has, err := dirHasEntries(h)
		if err != nil {
			slog.Warn("GetAgent: execution container home could not be inspected on fresh provision; refusing create",
				"agent", agentName, "agent_dir", agentDir, "home", h, "error", err)
			return fmt.Errorf("%w: agent %q: refusing to reuse an execution container home that cannot be inspected", config.ErrAgentStateConflict, agentName)
		}
		if !has {
			continue
		}
		if err := g.removeAll(h); err != nil {
			if errors.Is(err, ErrAgentFilesDeleteRefused) {
				return fmt.Errorf("%w: agent %q: refusing to reuse an execution container home: %w", config.ErrAgentStateConflict, agentName, err)
			}
			return fmt.Errorf("%w: agent %q: failed to wipe execution container home: %w", config.ErrAgentStateConflict, agentName, err)
		}
		if err := os.MkdirAll(h, 0755); err != nil {
			return fmt.Errorf("%w: agent %q: failed to recreate empty home: %w", config.ErrAgentStateConflict, agentName, err)
		}
		slog.Info("GetAgent: wiped leftover home on fresh provision for execution container",
			"agent", agentName, "agent_dir", agentDir, "home", h)
	}
	return nil
}

type allowSharedReprovisionContextKey struct{}

func contextWithAllowSharedReprovision(ctx context.Context) context.Context {
	return context.WithValue(ctx, allowSharedReprovisionContextKey{}, true)
}

func allowSharedReprovisionFromContext(ctx context.Context) bool {
	v, _ := ctx.Value(allowSharedReprovisionContextKey{}).(bool)
	return v
}

func GetAgent(ctx context.Context, agentName string, templateName string, agentImage string, harnessConfig string, projectPath string, profileName string, optionalStatus string, branch string, workspace string, inlineConfig ...*api.ScionConfig) (string, string, string, *api.ScionConfig, error) {
	projectDir, err := config.GetResolvedProjectDir(projectPath)
	if err != nil {
		return "", "", "", nil, err
	}

	util.Debugf("GetAgent: agentName=%s templateName=%q harnessConfig=%q projectPath=%q projectDir=%s",
		agentName, templateName, harnessConfig, projectPath, projectDir)

	ctx, agentDir, sharedWorkspace, err := withAgentStateDir(ctx, projectDir, agentName)
	if err != nil {
		return "", "", "", nil, err
	}
	// A broker start or restart of a shared-workspace agent requires its
	// broker-side agent dir; only a create (or an explicit K8s+NFS resume
	// re-provision where the shared workspace survived on NFS) provisions a
	// new one. A missing dir otherwise fails closed rather than provisioning
	// anywhere else.
	if sharedWorkspace && api.IsBrokerModeFromContext(ctx) && !api.IsFreshProvisionFromContext(ctx) && !allowSharedReprovisionFromContext(ctx) {
		if _, statErr := os.Stat(agentDir); os.IsNotExist(statErr) {
			return "", "", "", nil, fmt.Errorf("%w: agent %q has no broker-side state directory; re-create the agent", config.ErrAgentStateDirUnavailable, agentName)
		}
	}

	agentHome := config.GetAgentHomePath(projectDir, agentName)
	var agentWorkspace string
	if !sharedWorkspace {
		agentWorkspace = filepath.Join(agentDir, "workspace")
	}
	// sharedAgentWorkspace is the agent-scoped workspace on a shared Layout
	// (sharedLayoutAgentWorkspace), set below once the agent's persisted
	// workspace mode is known; "" otherwise.
	var sharedAgentWorkspace string
	resolveSharedAgentWorkspace := func() error {
		if sharedWorkspace || agentWorkspace == "" || sharedAgentWorkspace != "" {
			return nil
		}
		if !agentScopedWorkspace(ctx) {
			return nil
		}
		ws, err := sharedLayoutAgentWorkspace(ctx, nil, projectDir, agentName, agentDir)
		if err != nil {
			return err
		}
		if ws != "" {
			sharedAgentWorkspace = ws
			agentWorkspace = ws
		}
		return nil
	}

	// Remove other agents' kept directories in the same agents root whose
	// soft-delete retention window has passed (ptone/scion#4742).
	sweepExpiredKeptAgentDirsGuarded(filepath.Dir(agentDir), agentName, func(name string) string {
		return config.GetAgentHomePath(projectDir, name)
	}, func(name string) *agentFilesGuard {
		return projectAgentFilesGuard(ctx, projectDir, name, filepath.Join(filepath.Dir(agentDir), name))
	})

	// Execution containers hold human CLI credentials in $HOME (ptone/scion#8812
	// §3.4 I1/S8): on a fresh-provision create, never reuse a populated home
	// when either the requested or the recorded harness config is "shell".
	// Runs before handleAgentDirWithoutConfigGuarded so leftover homes (with or
	// without scion-agent.json, including after an offline-broker force-delete)
	// are wiped cleanly.
	if api.IsFreshProvisionFromContext(ctx) && shellFreshProvisionConfig(agentDir, agentHome, harnessConfig, inlineConfig) {
		if err := wipeShellHomeOnFreshProvisionGuarded(projectAgentFilesGuard(ctx, projectDir, agentName, agentDir), agentName, agentDir, agentHome); err != nil {
			return "", "", "", nil, err
		}
	}

	// Handle an agent directory that exists but has no config file. See
	// handleAgentDirWithoutConfigGuarded: a populated home is kept (adopted from
	// agent-info.json, or refused), and only a dir with no home state is
	// removed so it can be re-provisioned.
	if err := handleAgentDirWithoutConfigGuarded(projectAgentFilesGuard(ctx, projectDir, agentName, agentDir), agentName, agentDir, agentHome, agentWorkspace); err != nil {
		return "", "", "", nil, err
	}
	// The stale-directory handling above acts on the broker-local agent
	// directory only; the workspace is resolved after it.
	if err := resolveSharedAgentWorkspace(); err != nil {
		return "", "", "", nil, err
	}

	// An explicit --workspace agent has no managed per-agent worktree: its mount
	// is the operator's own directory, recovered on resume from the persisted
	// /workspace volume (see effectiveWorkspace in run.go). Treat it like a
	// shared-workspace agent by clearing agentWorkspace, so the managed-worktree
	// recovery below is skipped. Otherwise, when projectDir is itself a git repo,
	// that recovery would CreateWorktree a throwaway managed worktree and the
	// agent would silently edit that phantom branch instead of the operator's
	// explicit tree — breaking "edit the real tree in place" on resume.
	//
	// An empty-per-agent agent's persisted mode (design #2703) is ORed into
	// ctx, so a resume whose request lost the mode still recreates its
	// private directory below instead of a worktree or nothing.
	clonePerAgent := isClonePerAgentWorkspace(ctx) && workspace == "" && !sharedWorkspace
	if config.ScionAgentConfigExists(agentDir) {
		if persisted, cfgErr := (&config.Template{Path: agentDir}).LoadConfig(); cfgErr != nil {
			util.Debugf("GetAgent: could not load persisted config to check workspace mode: %v", cfgErr)
		} else if persisted != nil {
			if persisted.EmptyPerAgentWorkspace {
				ctx = api.ContextWithEmptyPerAgentWorkspace(ctx)
			}
			if agentWorkspace != "" && persisted.ExplicitWorkspace && !clonePerAgent {
				util.Debugf("GetAgent: explicit-workspace agent %q — skipping managed-worktree recovery", agentName)
				agentWorkspace = ""
			}
		}
	}
	// A persisted empty-per-agent mode applies to the workspace too.
	if err := resolveSharedAgentWorkspace(); err != nil {
		return "", "", "", nil, err
	}

	// If the managed workspace directory doesn't exist, try to recreate it.
	// Only do this for existing, fully-provisioned agents (config file present).
	// For new agents or stale directories, ProvisionAgent handles worktree creation.
	// Skipped for shared-workspace agents (agentWorkspace == "") because they
	// share the project-wide checkout and have no per-agent worktree.
	// An agent-scoped workspace on a shared Layout is created by Start's NFS
	// leaf helpers, with the share's modes, never here.
	if agentWorkspace != "" && sharedAgentWorkspace == "" && config.GetScionAgentConfigPath(agentDir) != "" {
		if _, err := os.Stat(agentWorkspace); os.IsNotExist(err) {
			if api.IsEmptyPerAgentWorkspaceFromContext(ctx) || clonePerAgent {
				// Empty-per-agent (design #2703) or clone-per-agent (e.g., an
				// agent migrated from shared-plain to clone-per-agent on the
				// local backend): recreate the private directory empty. Never
				// a worktree, even when projectDir sits in a git repository,
				// and never cleared so the agent falls back to another mount.
				if err := os.MkdirAll(agentWorkspace, 0755); err != nil {
					return "", "", "", nil, fmt.Errorf("failed to recreate workspace directory: %w", err)
				}
			} else if util.IsGitRepoDir(projectDir) {
				// Recreate the worktree for git-backed workspaces.
				targetBranch := branch
				if targetBranch == "" {
					targetBranch = api.Slugify(agentName)
				}
				removeWorkspaceWorktreeEntry(agentWorkspace)
				// Pin the git-lfs endpoint from the broker-recorded origin
				// (context on the linked route; GitClone fallback otherwise).
				recordedOrigin := api.RecordedOriginFromContext(ctx)
				if recordedOrigin == "" {
					if gc := api.GitCloneFromContext(ctx); gc != nil {
						recordedOrigin = gc.URL
					}
				}
				if err := util.CreateWorktreeWithOrigin(agentWorkspace, targetBranch, recordedOrigin); err != nil {
					// A repository config refusal is a policy decision, not a failed
					// recovery: refuse the start rather than continue without a
					// workspace.
					var refused *util.RepoConfigRefusedError
					if errors.As(err, &refused) {
						return "", "", "", nil, fmt.Errorf("recreate the missing worktree for agent %q: %w", agentName, err)
					}
					slog.Warn("GetAgent: could not recreate the missing worktree; continuing without a workspace",
						"agent", agentName, "path", agentWorkspace, "branch", targetBranch, "error", err)
					agentWorkspace = ""
				} else {
					util.Debugf("GetAgent: recreated missing worktree at %s (branch %s)", agentWorkspace, targetBranch)
				}
			} else {
				agentWorkspace = ""
			}
		}
	}

	// Load settings for default template
	vs, vsWarnings, err := config.LoadEffectiveSettingsFor(ctx, projectDir)
	if err != nil {
		util.Debugf("failed to load effective settings: %v", err)
	}
	config.PrintDeprecationWarnings(vsWarnings)
	defaultTemplate := "default"
	if vs != nil && vs.DefaultTemplate != "" {
		defaultTemplate = vs.DefaultTemplate
	}

	if _, err := os.Stat(agentDir); os.IsNotExist(err) {
		if templateName == "" {
			templateName = defaultTemplate
		}
		util.Debugf("GetAgent: agent dir does not exist, provisioning with template=%q", templateName)
		var ic *api.ScionConfig
		if len(inlineConfig) > 0 {
			ic = inlineConfig[0]
		}
		home, ws, cfg, err := ProvisionAgent(ctx, agentName, templateName, agentImage, harnessConfig, projectPath, profileName, optionalStatus, branch, workspace, ic)
		if err != nil {
			util.Debugf("GetAgent: ProvisionAgent failed: %v", err)
		} else {
			util.Debugf("GetAgent: ProvisionAgent succeeded, harness=%q harnessConfig=%q image=%q",
				cfg.Harness, cfg.HarnessConfig, cfg.Image)
		}
		return agentDir, home, ws, cfg, err
	}

	util.Debugf("GetAgent: agent dir exists, loading existing config from %s", agentDir)

	// When git clone is configured on a fresh provision (hub-dispatched
	// create), clear the workspace so sciontool performs a fresh clone. The
	// agent directory may be left over from a previous agent with the same
	// name that was deleted via the hub but whose local files were not
	// cleaned up. Without this, sciontool sees the old clone as "already
	// populated" and skips cloning.
	//
	// Gated on FreshProvision, not just GitClone being set: start also
	// carries GitClone, so a workspace that didn't survive a stop can be
	// recreated, but it must never clear a workspace that did survive —
	// that would discard un-pushed work.
	//
	// Not for an agent-scoped workspace on a shared Layout: the agent's
	// directory on the share is managed by the NFS workspace code (the leaf
	// helpers and RemoveNFSAgentFiles), never cleared from here.
	//
	// The check-then-act window between isWorkspaceEmptyDir and removeAll is
	// bounded and accepted here: this branch only runs on broker-local
	// workspaces during FreshProvision (sharedAgentWorkspace == ""),
	// removeAll is already os.OpenRoot-confined and symlink-safe via
	// projectAgentFilesGuard, and an empty->non-empty write after the check
	// is equivalent to a write between GetAgent returning and container start.
	if gitClone := api.GitCloneFromContext(ctx); gitClone != nil && api.IsFreshProvisionFromContext(ctx) && sharedAgentWorkspace == "" && agentWorkspace != "" {
		empty, err := isWorkspaceEmptyDir(agentWorkspace)
		if err != nil {
			return "", "", "", nil, fmt.Errorf("failed to inspect workspace %s before fresh clone: %w", agentWorkspace, err)
		}
		if !empty {
			util.Debugf("GetAgent: clearing existing workspace for git-clone re-provision: %s", agentWorkspace)
			if err := projectAgentFilesGuard(ctx, projectDir, agentName, agentDir).removeAll(agentWorkspace); err != nil {
				if errors.Is(err, ErrAgentFilesDeleteRefused) {
					return "", "", "", nil, fmt.Errorf("failed to clear the workspace for a fresh clone: %w", err)
				}
				util.Debugf("GetAgent: failed to clear workspace: %v", err)
			}
			if err := os.MkdirAll(agentWorkspace, 0755); err != nil {
				util.Debugf("GetAgent: failed to recreate workspace: %v", err)
			}
		}
	}

	// Load agent-info.json (read confined to the agent home; a link there is
	// refused, never read through). Its template is used only as described
	// below.
	var agentInfo *api.AgentInfo
	effectiveTemplate := defaultTemplate
	if infoData, err := readHomeAgentInfo(agentHome); err == nil {
		if err := json.Unmarshal(infoData, &agentInfo); err != nil {
			agentInfo = nil
		}
	}

	// The template chain comes from the template recorded in the agent's
	// broker-side image provenance (provisioning writes the same template
	// there and in agent-info.json), never from agent-info.json in the agent
	// home, which also replaces Info's template fields below. An agent
	// provisioned before that record existed keeps agent-info.json's
	// template. With a record that exists but cannot be used, no recorded
	// template applies (the settings default chain); Start then fails on
	// the same record.
	provenance, provErr := readImageProvenance(agentDir)
	if provErr != nil {
		logImageProvenanceError(agentName, provErr)
	}
	var templateRecord *api.AgentInfo
	switch {
	case provenance != nil:
		templateRecord = &api.AgentInfo{Template: provenance.Template, TemplateHash: provenance.TemplateHash}
	case provErr == nil:
		templateRecord = agentInfo
		// agent-info.json is in the agent home, which the agent can write:
		// its template is used only when it is a template slug, never as a
		// host directory or a remote source.
		if agentInfo != nil && agentInfo.Template != "" && !transfer.IsContentHash(agentInfo.Template) && !config.IsTemplateSlug(agentInfo.Template) {
			// The value is not logged: the agent wrote it.
			slog.Warn("Ignoring the template recorded in agent-info.json: not a template name", "agent", agentName)
			templateRecord = &api.AgentInfo{TemplateHash: agentInfo.TemplateHash}
		}
	}

	// A template recorded as loaded from a content-addressed cache (a
	// TemplateHash, or a content hash stored as the name by older versions)
	// is not available by name on this broker, so it is not looked up by
	// name: the agent loads from its persisted config alone, as it did when
	// the stored name was the cache directory's hash.
	hydratedTemplate := false
	if templateRecord != nil {
		hydratedTemplate = normalizeHydratedTemplateInfo(templateRecord, api.TemplateNameFromContext(ctx))
		if templateRecord.Template != "" {
			effectiveTemplate = templateRecord.Template
		}
	}
	if agentInfo != nil && templateRecord != agentInfo {
		if templateRecord != nil {
			agentInfo.Template, agentInfo.TemplateHash = templateRecord.Template, templateRecord.TemplateHash
		} else {
			agentInfo.Template, agentInfo.TemplateHash = "", ""
		}
	}

	// Load the agent's scion-agent.json from agent root
	// This might not contain Info anymore, but might contain other overrides
	tpl := &config.Template{Path: agentDir}
	agentCfg, err := tpl.LoadConfig()
	if err != nil {
		return agentDir, agentHome, agentWorkspace, nil, fmt.Errorf("failed to load agent config: %w", err)
	}

	var chain []*config.Template
	if hydratedTemplate {
		err = config.NewTemplateNotFoundError(effectiveTemplate, fmt.Sprintf("template %q was loaded from a content-addressed cache (%s)", effectiveTemplate, templateRecord.TemplateHash))
	} else {
		chain, err = templateChainFor(ctx, effectiveTemplate, projectPath, vs)
	}
	if err != nil {
		util.Debugf("GetAgent: template chain for %q not found: %v, returning agentCfg only (harness=%q image=%q)",
			effectiveTemplate, err, agentCfg.Harness, agentCfg.Image)
		resolveModelAliasForExistingAgent(ctx, agentCfg, projectDir)
		// Populate Info from agent-info.json here too, matching the
		// successful-lookup path below. scion-agent.json never carries Info
		// (json:"-"), so without this, run.go's own independent
		// template/profile resolution loses finalScionCfg.Info.Template and
		// .Profile whenever the on-disk template can't be found for the
		// same reason this lookup just failed — silently disabling both the
		// unresolvable-template image fallback and the saved-profile
		// fallback exactly when they matter most (ptone/scion#2156).
		if agentInfo != nil {
			agentCfg.Info = agentInfo
		}
		return agentDir, agentHome, agentWorkspace, agentCfg, nil
	}

	// Each template contributes its job keys only (ptone/scion#4524):
	// templateJobConfig drops its environment keys and its env, so a restart
	// never reintroduces them under the stored config. Start applies the
	// live template env as a final fill.
	mergedCfg := &api.ScionConfig{}
	for _, tpl := range chain {
		tplCfg, err := tpl.LoadConfig()
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to load config from template %s, skipping: %v\n", templateRef(tpl), err)
			continue
		}
		mergedCfg = config.MergeScionConfig(mergedCfg, templateJobConfig(ctx, tpl, tplCfg))
	}

	finalCfg := config.MergeScionConfig(mergedCfg, agentCfg)

	// Resolve model size aliases for existing agents.
	// Mirrors the alias resolution in ProvisionAgent (line 778-785).
	// This covers the case where scion-agent.json was written with a raw alias
	// (e.g. by applyInlineConfigUpdate before the hub-side fix) or where the
	// agent was created before the hub resolved aliases at storage time.
	resolveModelAliasForExistingAgent(ctx, finalCfg, projectDir)

	// Ensure Info is populated from agent-info.json if available
	if agentInfo != nil {
		finalCfg.Info = agentInfo
	}

	util.Debugf("GetAgent: existing agent config loaded, harness=%q harnessConfig=%q image=%q defaultHarnessConfig=%q",
		finalCfg.Harness, finalCfg.HarnessConfig, finalCfg.Image, finalCfg.DefaultHarnessConfig)

	return agentDir, agentHome, agentWorkspace, finalCfg, nil
}

// resolveModelAliasForExistingAgent resolves cfg.Model in place when it is
// still a size alias (e.g. "large"). It first tries the harness-config's
// model_aliases map resolved from disk (resolveHarnessConfigDir); when that
// can't be resolved — which is the common case for hub-dispatched agents
// that have no local template chain — it falls back to the harness's
// built-in alias table (harnesses/<name>/config.yaml, via
// harness.DefaultModelAliases). This is a no-op if cfg is nil, cfg.Model is
// empty, or cfg.Model is not a known alias.
//
// projectDir is the resolved project dir (config.GetResolvedProjectDir), the
// same one harness-config resolution uses elsewhere.
func resolveModelAliasForExistingAgent(ctx context.Context, cfg *api.ScionConfig, projectDir string) {
	if cfg == nil || cfg.Model == "" {
		return
	}

	aliases := map[string]string{}
	hcName := cfg.HarnessConfig
	if hcName == "" {
		hcName = cfg.DefaultHarnessConfig
	}
	if hcName != "" {
		if hcDir, err := resolveHarnessConfigDir(ctx, hcName, projectDir); err == nil && hcDir != nil {
			// hcDir.Config is a config.HarnessConfigEntry value (not a
			// pointer), so it can never itself be nil here; only its
			// ModelAliases map can be nil/empty, which len() handles safely.
			if len(hcDir.Config.ModelAliases) > 0 {
				aliases = hcDir.Config.ModelAliases
			}
		}
	}
	if len(aliases) == 0 && cfg.Harness != "" {
		aliases = harness.DefaultModelAliases(cfg.Harness)
	}
	if len(aliases) == 0 {
		return
	}

	resolved := config.ResolveModelAlias(cfg.Model, aliases)
	if resolved != cfg.Model {
		util.Debugf("resolveModelAliasForExistingAgent: resolved model alias %q → %q", cfg.Model, resolved)
		cfg.Model = resolved
	}
}

// isWorkspaceEmptyDir reports whether path does not exist or contains only
// workspace marker entries (api.IsWorkspaceMarkerEntry: .scion,
// .scion-volumes, .agents), the same rule as the clone step. Any read error
// other than fs.ErrNotExist is returned so callers fail closed rather than
// treating an unreadable workspace as empty.
func isWorkspaceEmptyDir(path string) (bool, error) {
	entries, err := os.ReadDir(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return true, nil
		}
		return false, err
	}
	for _, e := range entries {
		if !api.IsWorkspaceMarkerEntry(path, e.Name()) {
			return false, nil
		}
	}
	return true, nil
}

// infoTemplateFields returns the template name and content hash to record in
// agent-info.json for a template resolved to chain from templateName. When
// the template was loaded from a content-addressed cache directory, the
// directory's content hash is returned as hash and is never used as the
// name; the name is the slug carried by api.ContextWithTemplateName, or
// empty when no slug is known.
func infoTemplateFields(ctx context.Context, templateName string, chain []*config.Template) (name, hash string) {
	name = templateName
	dir := ""
	if len(chain) > 0 {
		last := chain[len(chain)-1]
		name = last.Name
		dir = last.Path
	} else if filepath.IsAbs(templateName) {
		dir = templateName
		name = filepath.Base(templateName)
	}
	if dir != "" && transfer.IsContentHash(filepath.Base(dir)) {
		hash = filepath.Base(dir)
	}
	if transfer.IsContentHash(name) {
		if hash == "" {
			hash = name
		}
		name = ""
	}
	if hash != "" {
		name = ""
		if slug := api.TemplateNameFromContext(ctx); slug != "" && !transfer.IsContentHash(slug) {
			name = slug
		}
	}
	return name, hash
}

// normalizeHydratedTemplateInfo reports whether info records a template
// loaded from a content-addressed cache, and in that case makes sure
// info.Template is a display name, never a content hash. Older versions
// stored the cache directory's hash as the template name; such a value is
// moved to TemplateHash. The name becomes slug when one is known, otherwise
// it is left empty. info is changed in memory only.
func normalizeHydratedTemplateInfo(info *api.AgentInfo, slug string) bool {
	if info == nil {
		return false
	}
	if transfer.IsContentHash(info.Template) {
		if info.TemplateHash == "" {
			info.TemplateHash = info.Template
		}
		info.Template = ""
	}
	if info.TemplateHash == "" {
		return false
	}
	if slug != "" && !transfer.IsContentHash(slug) {
		info.Template = slug
	}
	return true
}

// templateRef names tpl in messages: its name, or its path when it has no
// name (a template in a content-hash cache directory).
func templateRef(tpl *config.Template) string {
	if tpl.Name != "" {
		return tpl.Name
	}
	return tpl.Path
}

// applyBuiltinResourceDefaults applies config.ApplyBuiltinDefaultResources to
// cfg: the built-in CPU limit, raised for a larger CPU request, and a
// kubernetes.resources CPU limit for a larger Kubernetes-only CPU request.
//
// cfg.Kubernetes is replaced with a copy when its resources change, never
// mutated in place: the Kubernetes block may be shared with the template or
// harness config it was resolved from.
func applyBuiltinResourceDefaults(cfg *api.ScionConfig) {
	var k8sRes *api.K8sResources
	if cfg.Kubernetes != nil {
		k8sRes = cfg.Kubernetes.Resources
	}
	resources, newK8sRes := config.ApplyBuiltinDefaultResources(cfg.Resources, k8sRes)
	cfg.Resources = resources
	if newK8sRes != k8sRes {
		kc := *cfg.Kubernetes
		kc.Resources = newK8sRes
		cfg.Kubernetes = &kc
	}
}

// dirExists reports whether path exists and is a directory.
func dirExists(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.IsDir()
}

// worktreeInPlace reports whether path is a directory holding a .git entry,
// the minimum for a registered worktree to be usable. A registration whose
// directory or .git file was removed fails this.
func worktreeInPlace(path string) bool {
	if !dirExists(path) {
		return false
	}
	_, err := os.Lstat(filepath.Join(path, ".git"))
	return err == nil
}

// injectPromptFiles renders the agent instructions (with the mandatory
// preamble) and the system prompt into agentHome through h: Steps 4 and 5
// of ProvisionAgent, shared with the start-time re-render
// (rerenderProvisionedFiles). cfg is the agent's resolved config; a value
// inlineCfg sets is content, any other value is a file resolved in chain.
// When cfg names no file, the template's agents.md and system-prompt.md are
// picked up by convention and recorded in cfg. Instructions are rendered
// before the system prompt, which a harness may prepend to them. isOn drives
// the preamble's experiment gates (experimentOn; nil: every gate off). It
// reports whether a system prompt was rendered.
func injectPromptFiles(h api.Harness, agentHome string, chain []*config.Template, finalScionCfg, inlineCfg *api.ScionConfig, isOn func(string) bool) (systemPromptRendered bool, err error) {
	// Load mandatory preamble — prepended to all agent instructions.
	mandatoryPreamble, err := loadMandatoryPreamble(resources.MandatoryBoilerplateFS(), isOn)
	if err != nil {
		return false, fmt.Errorf("failed to load mandatory boilerplate: %w", err)
	}

	// Determine whether inline config provided content directly (already resolved).
	// If so, we skip template-based file resolution for that field.
	inlineProvidedAgentInstructions := inlineCfg != nil && inlineCfg.AgentInstructions != ""
	inlineProvidedSystemPrompt := inlineCfg != nil && inlineCfg.SystemPrompt != ""

	if len(chain) > 0 {
		lastTpl := chain[len(chain)-1]

		// Convention-based auto-detection: if agent_instructions is not set in
		// the template config but an agents.md file exists in the template
		// directory, use it automatically. This prevents a common oversight
		// where a template author creates the file but forgets to reference it
		// in scion-agent.yaml.
		if finalScionCfg.AgentInstructions == "" {
			// Detected only as a plain file inside the template directory,
			// looked up as the content read will read it (no link followed).
			if config.TemplateHasContentFile(lastTpl, "agents.md") {
				util.Debugf("ProvisionAgent: agent_instructions not set in config, auto-detected agents.md in template %s", lastTpl.Path)
				finalScionCfg.AgentInstructions = "agents.md"
			}
		}

		if finalScionCfg.AgentInstructions != "" {
			var content []byte
			if inlineProvidedAgentInstructions {
				// Inline config already has resolved content — use it directly
				content = []byte(finalScionCfg.AgentInstructions)
				util.Debugf("ProvisionAgent: using inline agent_instructions (%d bytes)", len(content))
			} else {
				util.Debugf("ProvisionAgent: resolving agent_instructions=%q across template chain (%d templates)", finalScionCfg.AgentInstructions, len(chain))
				var err error
				content, err = config.ResolveContentInChain(chain, finalScionCfg.AgentInstructions)
				if err != nil {
					return false, fmt.Errorf("failed to resolve agent_instructions: %w", err)
				}
			}
			composed := composeInstructions(mandatoryPreamble, content)
			if composed != nil {
				util.Debugf("ProvisionAgent: injecting agent instructions (%d bytes) into %s", len(composed), agentHome)
				if err := h.InjectAgentInstructions(agentHome, composed); err != nil {
					return false, fmt.Errorf("failed to inject agent instructions: %w", err)
				}
			} else {
				util.Debugf("ProvisionAgent: both mandatory preamble and template content are nil, skipping injection")
			}
		} else if len(mandatoryPreamble) > 0 {
			util.Debugf("ProvisionAgent: no agent_instructions configured; injecting mandatory preamble only (%d bytes)", len(mandatoryPreamble))
			if err := h.InjectAgentInstructions(agentHome, mandatoryPreamble); err != nil {
				return false, fmt.Errorf("failed to inject agent instructions: %w", err)
			}
		} else {
			util.Debugf("ProvisionAgent: no agent_instructions configured and no agents.md found in template")
		}

		// Step 5: Inject system prompt
		// Convention-based auto-detection for system prompt as well.
		if finalScionCfg.SystemPrompt == "" {
			// Detected only as a plain file inside the template directory,
			// looked up as the content read will read it (no link followed).
			if config.TemplateHasContentFile(lastTpl, "system-prompt.md") {
				util.Debugf("ProvisionAgent: system_prompt not set in config, auto-detected system-prompt.md in template %s", lastTpl.Path)
				finalScionCfg.SystemPrompt = "system-prompt.md"
			}
		}

		if finalScionCfg.SystemPrompt != "" {
			var content []byte
			if inlineProvidedSystemPrompt {
				// Inline config already has resolved content — use it directly
				content = []byte(finalScionCfg.SystemPrompt)
				util.Debugf("ProvisionAgent: using inline system_prompt (%d bytes)", len(content))
			} else {
				util.Debugf("ProvisionAgent: resolving system_prompt=%q across template chain (%d templates)", finalScionCfg.SystemPrompt, len(chain))
				var err error
				content, err = config.ResolveContentInChain(chain, finalScionCfg.SystemPrompt)
				if err != nil {
					return false, fmt.Errorf("failed to resolve system_prompt: %w", err)
				}
				// The default template, first in every chain, ships a
				// placeholder; it is no system prompt. Inline content is
				// staged as given.
				if config.IsPlaceholderSystemPrompt(content) {
					util.Debugf("ProvisionAgent: system_prompt resolved to placeholder content, not injecting")
					content = nil
				}
			}
			if content != nil {
				util.Debugf("ProvisionAgent: injecting system prompt (%d bytes) into %s", len(content), agentHome)
				if err := h.InjectSystemPrompt(agentHome, content); err != nil {
					return false, fmt.Errorf("failed to inject system prompt: %w", err)
				}
				systemPromptRendered = true
			}
		}
	} else if inlineCfg != nil {
		// No template chain, but inline config may have content fields
		if finalScionCfg.AgentInstructions != "" {
			content := []byte(finalScionCfg.AgentInstructions)
			composed := composeInstructions(mandatoryPreamble, content)
			util.Debugf("ProvisionAgent: injecting inline agent_instructions (%d bytes, no template)", len(composed))
			if err := h.InjectAgentInstructions(agentHome, composed); err != nil {
				return false, fmt.Errorf("failed to inject agent instructions: %w", err)
			}
		} else if len(mandatoryPreamble) > 0 {
			util.Debugf("ProvisionAgent: injecting mandatory preamble only (%d bytes, no template, no inline instructions)", len(mandatoryPreamble))
			if err := h.InjectAgentInstructions(agentHome, mandatoryPreamble); err != nil {
				return false, fmt.Errorf("failed to inject agent instructions: %w", err)
			}
		}
		if finalScionCfg.SystemPrompt != "" {
			content := []byte(finalScionCfg.SystemPrompt)
			util.Debugf("ProvisionAgent: injecting inline system_prompt (%d bytes, no template)", len(content))
			if err := h.InjectSystemPrompt(agentHome, content); err != nil {
				return false, fmt.Errorf("failed to inject system prompt: %w", err)
			}
			systemPromptRendered = true
		}
	}
	return systemPromptRendered, nil
}

// resolveAndInstallSkills is Step 3b of ProvisionAgent: it resolves and
// installs the skill references skills (installSkillsIntoHome), then
// writes the resolution record (S4) into the agent home and stages it for
// a container-script harness, both confined to the home. It returns the
// record, nil when nothing was installed.
func resolveAndInstallSkills(ctx context.Context, agentName, projectDir string, h api.Harness, agentHome string, skills []api.SkillReference) (*SkillResolutionRecord, error) {
	record, err := installSkillsIntoHome(ctx, agentName, projectDir, h, agentHome, skills)
	if err != nil || record == nil {
		return nil, err
	}
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := writeHomeFile(agentHome, path.Join(".scion", resolvedSkillsInputName), data, 0o644); err != nil {
		util.Debugf("provision: failed to write resolution record: %v", err)
	}
	// Stage resolved-skills.json for container-script harnesses.
	if _, isContainerScript := h.(*harness.ContainerScriptHarness); isContainerScript {
		if err := writeHomeFile(agentHome, path.Join(".scion", "harness", "inputs", resolvedSkillsInputName), data, 0o644); err != nil {
			util.Debugf("provision: failed to stage resolution record: %v", err)
		}
	}
	return record, nil
}

// skillScratchDir creates the broker-owned scratch directory skills are
// resolved, downloaded and verified in before they are installed into an
// agent home; a variable so tests can observe its removal.
var skillScratchDir = func() (string, error) { return os.MkdirTemp("", "scion-skills-") }

// installSkillsIntoHome resolves the skill references skills with the
// context's skill resolver into a new broker-owned scratch directory
// (outside every container mount; removed again on every return), then
// installs each resolved skill into agentHome's skills directory for h
// with agenthome.InstallTreeFrom, so nothing is staged in, read from or
// written through a link in the home. The record lists the skills
// already in the home's skills directory as local. Required skills fail
// closed. It returns the record, nil when nothing was installed. It is
// shared by ProvisionAgent and the start-time re-render.
func installSkillsIntoHome(ctx context.Context, agentName, projectDir string, h api.Harness, agentHome string, skills []api.SkillReference) (*SkillResolutionRecord, error) {
	skillsDir, err := harnessSkillsDir(h)
	if err != nil {
		return nil, err
	}
	if skillsDir == "" {
		// Fail closed when a non-shell harness has no skills_dir and required
		// skills are declared (ptone/scion#9746). The reserved shell harness
		// is an execution container, not an LLM harness, so it skips skills.
		if _, isShell := h.(*harness.Shell); !isShell {
			if requiredURIs := collectRequiredSkillURIs(skills); len(requiredURIs) > 0 {
				return nil, &SkillResolutionError{
					URI:     requiredURIs[0],
					Code:    SkillErrCodeInstallFailed,
					Message: "harness does not support skills (no skills_dir configured; set skills_dir in the harness config or mark the skill optional)",
				}
			}
		}
		if len(skills) > 0 {
			slog.DebugContext(ctx, "provision: harness has no skills directory configured; skipping skill resolution",
				"agent", agentName, "harness", h.Name(), "skipped", len(skills))
		}
		return nil, nil
	}
	// Optional scion-platform:// entries are display-only: Step 3a2 installs
	// those skills, so they are left out of resolution rather than logged as
	// skipped on every start (ptone/scion#5431).
	skills = resolvableSkillRefs(skills)
	if len(skills) == 0 {
		return nil, nil
	}
	scratch, err := skillScratchDir()
	if err != nil {
		return nil, fmt.Errorf("failed to create skill scratch directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(scratch) }()
	record, err := resolveSkillsToScratch(ctx, agentName, projectDir, skillsDir, scratch, skills)
	if err != nil || record == nil {
		return nil, err
	}
	if err := installStagedSkills(agentHome, scratch, skillsDir, record, localSkillProvenanceFromContext(ctx)); err != nil {
		return nil, err
	}
	return record, nil
}

// installStagedSkills installs each skill of record from scratch into the
// agent home and prepends the skills already in the home to record as
// local.
func installStagedSkills(agentHome, scratch, skillsDir string, record *SkillResolutionRecord, provenance map[string]localSkillProvenance) error {
	home, err := agenthome.Open(agentHome)
	if err != nil {
		return err
	}
	defer func() { _ = home.Close() }()
	src, err := agenthome.Open(scratch)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	resolved := map[string]bool{}
	for _, e := range record.Skills {
		name := path.Base(e.InstalledPath)
		if name == "." || name == "/" || name == ".." || strings.ContainsAny(name, "/\\") {
			return fmt.Errorf("invalid installed skill name %q", name)
		}
		resolved[name] = true
		rel := skillRel(skillsDir, name)
		if err := home.InstallTreeFrom(src, rel, rel, skillTreeLimits); err != nil {
			return fmt.Errorf("install skill %s: %w", name, homeSkillError(name, err))
		}
	}
	local, err := homeLocalSkills(home, skillsDir, resolved, provenance)
	if err != nil {
		return err
	}
	record.Skills = append(local, record.Skills...)
	return nil
}

// resolveSkillsToScratch resolves skills with the context's skill
// resolver and installs them under scratch/skillsDir. Required skills
// fail closed. It returns the record, nil when nothing was installed.
func resolveSkillsToScratch(ctx context.Context, agentName, projectDir, skillsDir, scratch string, skills []api.SkillReference) (*SkillResolutionRecord, error) {
	var resolvedSkillsRecord *SkillResolutionRecord
	if len(skills) > 0 {
		resolver := SkillResolverFromContext(ctx)
		if resolver == nil {
			// S1: Fail closed for required skills
			requiredURIs := collectRequiredSkillURIs(skills)
			if len(requiredURIs) > 0 {
				return nil, fmt.Errorf(
					"skill resolution failed: %d required skill(s) declared but no skill resolver available\n"+
						"  skills: %s\n"+
						"  hint: connect to a Hub or mark skills as optional",
					len(requiredURIs), strings.Join(requiredURIs, ", "))
			}
			util.Debugf("provision: %d optional skill(s) declared but no resolver available, skipping", len(skills))
		} else {
			projectID := ResolveProjectIDFromContext(ctx)
			if projectID == "" {
				projectID, _ = config.ReadProjectID(projectDir)
			}
			resolveOpts := ResolveOpts{
				ProjectID: projectID,
				UserID:    ResolveUserIDFromContext(ctx),
			}

			skillFetchStart := time.Now()
			result, err := resolver.Resolve(ctx, skills, resolveOpts)
			slog.Info("provision: skill fetch complete", "agent", agentName,
				"elapsed_ms", time.Since(skillFetchStart).Milliseconds(),
				"requested", len(skills), "ok", err == nil)
			if err != nil {
				return nil, fmt.Errorf("skill resolution failed: %w", err)
			}

			// S1 completeness: build requested URI set
			requestedURIs := make(map[string]*api.SkillReference, len(skills))
			for i := range skills {
				requestedURIs[skills[i].URI] = &skills[i]
			}

			resolvedURIs := make(map[string]bool)
			errorURIs := make(map[string]bool)

			for _, rs := range result.Resolved {
				if _, ok := requestedURIs[rs.URI]; !ok {
					return nil, fmt.Errorf(
						"resolver returned unrequested skill %q — possible resolver bug or injection", rs.URI)
				}
				if resolvedURIs[rs.URI] {
					return nil, fmt.Errorf(
						"resolver returned duplicate resolved skill %q", rs.URI)
				}
				resolvedURIs[rs.URI] = true
			}

			for _, re := range result.Errors {
				errorURIs[re.URI] = true
				ref := requestedURIs[re.URI]
				if ref == nil || !ref.Optional {
					return nil, &SkillResolutionError{URI: re.URI, Code: re.Code, Message: re.Message, RetryAfter: re.RetryAfter, Status: re.Status}
				}
				slog.WarnContext(ctx, "optional skill could not be resolved; skipped",
					"skill_uri", LoggedSkillRef(re.URI), "code", re.Code,
					"reason", ResolverReasonForLog(re.URI, re.Message))
			}

			// S1: verify every requested URI has an outcome
			for uri, ref := range requestedURIs {
				if !resolvedURIs[uri] && !errorURIs[uri] {
					if ref.Optional {
						slog.WarnContext(ctx, "optional skill missing from resolver response; skipped",
							"skill_uri", LoggedSkillRef(uri), "reason", "missing from resolver response")
					} else {
						return nil, fmt.Errorf(
							"required skill %q missing from resolver response — S1 fail-closed", LoggedSkillRef(uri))
					}
				}
			}

			if len(result.Resolved) > 0 {
				if skillsDir == "" {
					return nil, fmt.Errorf("harness does not support skills (no skills directory configured)")
				}
				skillsDest := filepath.Join(scratch, filepath.FromSlash(skillsDir))
				// The requested ref is authoritative for Optional: a resolver
				// that does not copy it must not make an optional skill's
				// install failure fail the create (#5020).
				for i := range result.Resolved {
					result.Resolved[i].Optional = requestedURIs[result.Resolved[i].URI].Optional
				}
				// Skipped optional skills are logged as warnings by
				// installResolvedSkills.
				record, _, err := installResolvedSkills(ctx, result.Resolved, skillsDest, scratch)
				if err != nil {
					// A required skill's install failure is already a
					// *SkillResolutionError naming the skill; return it as
					// is so the broker reports it as a skill resolution
					// failure rather than a generic runtime error.
					var skillErr *SkillResolutionError
					if errors.As(err, &skillErr) {
						return nil, skillErr
					}
					return nil, fmt.Errorf("skill installation failed: %w", err)
				}
				record.Resolver = resolverName(resolver)
				resolvedSkillsRecord = record
			}
		}
	}
	return resolvedSkillsRecord, nil
}

// servicesFileName is the file, in the agent home's .scion directory, that
// sciontool reads the agent's services from at container startup.
const servicesFileName = "scion-services.yaml"

// writeServicesFile writes services to the agent home's scion-services.yaml
// for sciontool to consume at container startup. Shared by ProvisionAgent
// and the start-time re-render (rerenderProvisionedFiles).
//
// The write is confined to the agent home (writeHomeFile): an existing home
// is one the agent's container could change.
func writeServicesFile(agentHome string, services []api.ServiceSpec) error {
	servicesData, err := yaml.Marshal(services)
	if err != nil {
		return fmt.Errorf("failed to marshal services config: %w", err)
	}
	if err := writeHomeFile(agentHome, filepath.Join(".scion", servicesFileName), servicesData, 0o644); err != nil {
		return fmt.Errorf("failed to write %s: %w", servicesFileName, err)
	}
	return nil
}

// reconcileServicesFile writes scion-services.yaml when services are
// configured or removes any stale copy in agentHome when empty, confined to
// the agent home.
func reconcileServicesFile(agentHome string, services []api.ServiceSpec) error {
	if len(services) > 0 {
		return writeServicesFile(agentHome, services)
	}
	h, err := agenthome.Open(agentHome)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	defer func() { _ = h.Close() }()
	return h.RemoveAll(".scion/" + servicesFileName)
}
