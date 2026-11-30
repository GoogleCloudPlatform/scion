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
	"path/filepath"
	"slices"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/provision"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

// Tests for ptone/scion#6901: ProvisionAgent must unregister a sharer entry
// it registered when a later step in the same provision call fails, on both
// the create and attach (join) paths, without disturbing pre-existing sharers.

type failingSkillResolver struct {
	err error
}

func (f failingSkillResolver) Resolve(_ context.Context, _ []api.SkillReference, _ ResolveOpts) (*ResolveResult, error) {
	return nil, f.err
}

func TestProvisionAgent_FailureAfterRegisterSharer_CreatePath(t *testing.T) {
	scionDir, _ := reprovisionSetup(t)
	projectDir := filepath.Dir(scionDir)
	if err := os.Chdir(projectDir); err != nil {
		t.Fatal(err)
	}
	resolvedScionDir, err := config.GetResolvedProjectDir(scionDir)
	if err != nil {
		t.Fatalf("GetResolvedProjectDir: %v", err)
	}
	root, err := util.RepoRootDir(projectDir)
	if err != nil {
		t.Fatalf("RepoRootDir: %v", err)
	}

	ctx := ContextWithSkillResolver(context.Background(), failingSkillResolver{err: errors.New("injected post-register failure")})
	inlineCfg := &api.ScionConfig{
		Skills: []api.SkillReference{{URI: "hub://skills/required-fail"}},
	}

	branch := "create-fail-branch"
	_, _, _, err = ProvisionAgent(ctx, "agent-fail", "default", "", "", scionDir, "", "created", branch, "", inlineCfg)
	if err == nil {
		t.Fatal("expected ProvisionAgent to fail after sharer registration")
	}

	sharers, _, err := provision.ListSharers(root, resolvedScionDir, branch)
	if err != nil {
		t.Fatalf("ListSharers: %v", err)
	}
	if len(sharers) != 0 {
		t.Fatalf("expected no stale sharer entries after failed create provision, got %v", sharers)
	}
}

func TestProvisionAgent_FailureAfterRegisterSharer_AttachPath(t *testing.T) {
	scionDir, _ := reprovisionSetup(t)
	projectDir := filepath.Dir(scionDir)
	if err := os.Chdir(projectDir); err != nil {
		t.Fatal(err)
	}
	resolvedScionDir, err := config.GetResolvedProjectDir(scionDir)
	if err != nil {
		t.Fatalf("GetResolvedProjectDir: %v", err)
	}
	root, err := util.RepoRootDir(projectDir)
	if err != nil {
		t.Fatalf("RepoRootDir: %v", err)
	}

	branch := "attach-fail-branch"
	if _, _, _, err := ProvisionAgent(context.Background(), "agent-a", "default", "", "", scionDir, "", "created", branch, ""); err != nil {
		t.Fatalf("provision agent-a: %v", err)
	}
	wtA := filepath.Join(resolvedScionDir, "agents", "agent-a", "workspace")
	if _, err := os.Stat(filepath.Join(wtA, ".git")); err != nil {
		t.Fatalf("setup: expected worktree at %s: %v", wtA, err)
	}

	// Second agent attaches to agent-a's worktree, registers as sharer, then fails.
	ctx := ContextWithSkillResolver(context.Background(), failingSkillResolver{err: errors.New("injected post-register failure")})
	inlineCfg := &api.ScionConfig{
		Skills: []api.SkillReference{{URI: "hub://skills/required-fail"}},
	}
	_, _, _, err = ProvisionAgent(ctx, "agent-b", "default", "", "", scionDir, "", "created", branch, "", inlineCfg)
	if err == nil {
		t.Fatal("expected ProvisionAgent (attach) to fail after sharer registration")
	}

	// agent-b must be unregistered; agent-a and its live worktree must be untouched.
	sharers, wtPath, err := provision.ListSharers(root, resolvedScionDir, branch)
	if err != nil {
		t.Fatalf("ListSharers: %v", err)
	}
	if !slices.Equal(sharers, []string{"agent-a"}) {
		t.Fatalf("expected sharers=[agent-a] after failed attach provision, got %v", sharers)
	}
	if wtPath != wtA {
		t.Fatalf("worktreePath = %q, want %q", wtPath, wtA)
	}
	if _, err := os.Stat(filepath.Join(wtA, ".git")); err != nil {
		t.Fatalf("agent-a's live worktree must remain intact after agent-b failed: %v", err)
	}

	// Deleting agent-a must now see it as the sole sharer and remove the worktree.
	if _, err := DeleteAgentFiles("agent-a", scionDir, true); err != nil {
		t.Fatalf("DeleteAgentFiles(agent-a): %v", err)
	}
	if _, err := os.Stat(wtA); !os.IsNotExist(err) {
		t.Fatalf("expected agent-a's worktree to be removed after deleting sole real owner, stat err=%v", err)
	}
}

func TestProvisionAgent_FailurePreservesPreExistingSharerOnReprovision(t *testing.T) {
	scionDir, _ := reprovisionSetup(t)
	projectDir := filepath.Dir(scionDir)
	if err := os.Chdir(projectDir); err != nil {
		t.Fatal(err)
	}
	resolvedScionDir, err := config.GetResolvedProjectDir(scionDir)
	if err != nil {
		t.Fatalf("GetResolvedProjectDir: %v", err)
	}
	root, err := util.RepoRootDir(projectDir)
	if err != nil {
		t.Fatalf("RepoRootDir: %v", err)
	}

	branch := "reprovision-fail-branch"
	if _, _, _, err := ProvisionAgent(context.Background(), "agent-a", "default", "", "", scionDir, "", "created", branch, ""); err != nil {
		t.Fatalf("initial provision agent-a: %v", err)
	}

	// Reprovisioning the already-registered agent fails after attach/RegisterSharer.
	ctx := api.ContextWithReprovision(context.Background())
	ctx = ContextWithSkillResolver(ctx, failingSkillResolver{err: errors.New("injected reprovision failure")})
	inlineCfg := &api.ScionConfig{
		Skills: []api.SkillReference{{URI: "hub://skills/required-fail"}},
	}
	_, _, _, err = ProvisionAgent(ctx, "agent-a", "default", "", "", scionDir, "", "created", branch, "", inlineCfg)
	if err == nil {
		t.Fatal("expected reprovision to fail")
	}

	// agent-a was already registered before the failed reprovision, so its entry must remain.
	sharers, _, err := provision.ListSharers(root, resolvedScionDir, branch)
	if err != nil {
		t.Fatalf("ListSharers: %v", err)
	}
	if !slices.Equal(sharers, []string{"agent-a"}) {
		t.Fatalf("expected pre-existing sharer [agent-a] to remain after failed reprovision, got %v", sharers)
	}
}
