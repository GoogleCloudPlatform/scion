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
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/provision"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

// Tests for ptone/scion#5597: a non-forced delete of the last sharer on a
// locked shared worktree fails closed and preserves the sharer registry entry;
// a forced delete removes the locked worktree entry and clears the registry
// entry, without affecting other sharers or containment guards.

func lockGitWorktree(t *testing.T, repoRoot, wtPath string) {
	t.Helper()
	cmd := exec.Command("git", "-C", repoRoot, "worktree", "lock", "--reason", "test-lock", wtPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git worktree lock %s: %v\n%s", wtPath, err, string(out))
	}
}

func gitWorktreeListOutput(t *testing.T, repoRoot string) string {
	t.Helper()
	cmd := exec.Command("git", "-C", repoRoot, "worktree", "list", "--porcelain")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git worktree list: %v\n%s", err, string(out))
	}
	return string(out)
}

func TestDeleteLastSharer_LockedWorktree_NonForcedFailsClosed_ForcedClears(t *testing.T) {
	p := newSharerKeyProject(t)
	wt := p.add(t, "agent-a", "id-a", "locked-branch")
	lockGitWorktree(t, p.base, wt)

	// Non-forced delete must fail closed and keep the sharer registry entry.
	if _, err := DeleteHubAgentFiles("agent-a", "id-a", p.scionDir, "", false); err == nil {
		t.Fatal("expected non-forced DeleteHubAgentFiles to fail on a locked worktree")
	}
	sharers, _, err := provision.ListSharers(p.base, p.scionDir, "locked-branch")
	if err != nil {
		t.Fatalf("ListSharers after non-forced failure: %v", err)
	}
	if !slices.Equal(sharers, []string{"id-a"}) {
		t.Fatalf("expected sharer registry to keep [id-a] after non-forced failure, got %v", sharers)
	}
	if !strings.Contains(gitWorktreeListOutput(t, p.base), wt) {
		t.Fatalf("expected locked worktree entry %s to remain in git worktree list after non-forced failure", wt)
	}

	// Forced delete must remove the locked worktree entry and clear the registry.
	if _, err := DeleteHubAgentFilesForced("agent-a", "id-a", p.scionDir, "", false); err != nil {
		t.Fatalf("DeleteHubAgentFilesForced: %v", err)
	}
	if _, err := os.Stat(wt); !os.IsNotExist(err) {
		t.Fatalf("expected worktree %s to be removed after forced delete, stat err=%v", wt, err)
	}
	if strings.Contains(gitWorktreeListOutput(t, p.base), wt) {
		t.Fatalf("expected locked worktree entry %s to be gone from git worktree list after forced delete", wt)
	}
	sharers, _, err = provision.ListSharers(p.base, p.scionDir, "locked-branch")
	if err != nil {
		t.Fatalf("ListSharers after forced delete: %v", err)
	}
	if len(sharers) != 0 {
		t.Fatalf("expected sharer registry to be empty after forced delete, got %v", sharers)
	}
}

func TestDeleteLastSharer_LockedWorktree_ForcedDirectlyRemovesBranch(t *testing.T) {
	p := newSharerKeyProject(t)
	wt := p.add(t, "agent-a", "id-a", "locked-branch-del")
	lockGitWorktree(t, p.base, wt)

	branchDeleted, err := DeleteHubAgentFilesForced("agent-a", "id-a", p.scionDir, "", true)
	if err != nil {
		t.Fatalf("DeleteHubAgentFilesForced: %v", err)
	}
	if !branchDeleted {
		t.Fatal("expected branchDeleted=true when forced delete clears a locked worktree on its branch")
	}
	if util.BranchExistsIn(p.base, "locked-branch-del") {
		t.Fatal("expected branch locked-branch-del to be deleted")
	}
	if _, err := os.Stat(wt); !os.IsNotExist(err) {
		t.Fatalf("expected worktree %s to be removed, stat err=%v", wt, err)
	}
	if strings.Contains(gitWorktreeListOutput(t, p.base), wt) {
		t.Fatalf("expected locked worktree entry %s to be gone from git worktree list", wt)
	}
	sharers, _, err := provision.ListSharers(p.base, p.scionDir, "locked-branch-del")
	if err != nil {
		t.Fatalf("ListSharers: %v", err)
	}
	if len(sharers) != 0 {
		t.Fatalf("expected empty sharers after forced delete, got %v", sharers)
	}
}

func TestDeleteSharer_LockedWorktree_OtherSharersUnaffected(t *testing.T) {
	p := newSharerKeyProject(t)
	wt := p.add(t, "agent-a", "id-a", "shared-locked")
	_ = p.add(t, "agent-b", "id-b", "shared-locked")
	lockGitWorktree(t, p.base, wt)

	// Forced delete of agent-a must only detach id-a while id-b still shares the worktree.
	if _, err := DeleteHubAgentFilesForced("agent-a", "id-a", p.scionDir, "", true); err != nil {
		t.Fatalf("DeleteHubAgentFilesForced(agent-a): %v", err)
	}
	if _, err := os.Stat(filepath.Join(wt, ".git")); err != nil {
		t.Fatalf("shared worktree must remain while id-b is still a sharer: %v", err)
	}
	sharers, _, err := provision.ListSharers(p.base, p.scionDir, "shared-locked")
	if err != nil {
		t.Fatalf("ListSharers: %v", err)
	}
	if !slices.Equal(sharers, []string{"id-b"}) {
		t.Fatalf("expected remaining sharers=[id-b], got %v", sharers)
	}
}

func TestAgentManager_DeleteTarget_ForceContextPlumbing(t *testing.T) {
	p := newSharerKeyProject(t)
	wt := p.add(t, "agent-a", "id-a", "mgr-locked")
	lockGitWorktree(t, p.base, wt)

	mgr := NewManager(&runtime.MockRuntime{})

	// Non-forced context fails closed.
	if _, err := mgr.DeleteTarget(context.Background(), "agent-a", "id-a", runtime.RunRef{}, true, p.scionDir, false); err == nil {
		t.Fatal("expected non-forced DeleteTarget to fail on a locked worktree")
	}

	// Forced context clears the locked worktree and registry entry.
	ctx := api.ContextWithForceDelete(context.Background())
	if _, err := mgr.DeleteTarget(ctx, "agent-a", "id-a", runtime.RunRef{}, true, p.scionDir, false); err != nil {
		t.Fatalf("forced DeleteTarget: %v", err)
	}
	sharers, _, err := provision.ListSharers(p.base, p.scionDir, "mgr-locked")
	if err != nil {
		t.Fatalf("ListSharers: %v", err)
	}
	if len(sharers) != 0 {
		t.Fatalf("expected empty sharers after forced DeleteTarget, got %v", sharers)
	}
}

func TestDeleteLastSharer_ForcedStillRespectsContainment(t *testing.T) {
	p := newSharerKeyProject(t)
	wt := p.add(t, "agent-a", "id-a", "escape-branch")

	// Replace the worktree directory with a symlink pointing outside repoRoot.
	outside := t.TempDir()
	sentinel := filepath.Join(outside, "keep.txt")
	if err := os.WriteFile(sentinel, []byte("precious"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(wt); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, wt); err != nil {
		t.Fatal(err)
	}

	_, err := DeleteHubAgentFilesForced("agent-a", "id-a", p.scionDir, "", false)
	if !errors.Is(err, ErrAgentFilesDeleteRefused) {
		t.Fatalf("expected ErrAgentFilesDeleteRefused for symlink escaping repoRoot, got: %v", err)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("forced delete must never follow a symlink outside repoRoot: %v", err)
	}
}
