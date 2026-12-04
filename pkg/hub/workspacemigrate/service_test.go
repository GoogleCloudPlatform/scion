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
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type memMigrationStore struct {
	mu          sync.Mutex
	projects    map[string]*store.Project
	agents      map[string]*store.Agent
	migrations  map[string]*store.ProjectWorkspaceMigration
	order       []string
	commitErr   error
	commitCalls int
}

func newMemStore() *memMigrationStore {
	return &memMigrationStore{
		projects:   map[string]*store.Project{},
		agents:     map[string]*store.Agent{},
		migrations: map[string]*store.ProjectWorkspaceMigration{},
	}
}

func (m *memMigrationStore) GetProject(_ context.Context, id string) (*store.Project, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.projects[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	cp := *p
	cp.Labels = maps.Clone(p.Labels)
	cp.SharedDirs = append([]api.SharedDir(nil), p.SharedDirs...)
	return &cp, nil
}

func (m *memMigrationStore) ListAgents(_ context.Context, filter store.AgentFilter, _ store.ListOptions) (*store.ListResult[store.Agent], error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var items []store.Agent
	for _, a := range m.agents {
		if filter.ProjectID == "" || a.ProjectID == filter.ProjectID {
			items = append(items, *a)
		}
	}
	return &store.ListResult[store.Agent]{Items: items, TotalCount: len(items)}, nil
}

func (m *memMigrationStore) CreateProjectWorkspaceMigration(_ context.Context, mig *store.ProjectWorkspaceMigration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, existing := range m.migrations {
		if existing.ProjectID == mig.ProjectID && store.IsWorkspaceMigrationClaimState(existing.State) {
			return store.ErrWorkspaceMigrationInProgress
		}
	}
	if mig.ID == "" {
		mig.ID = uuid.New().String()
	}
	cp := *mig
	m.migrations[mig.ID] = &cp
	m.order = append(m.order, mig.ID)
	return nil
}

func (m *memMigrationStore) GetProjectWorkspaceMigration(_ context.Context, id string) (*store.ProjectWorkspaceMigration, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	mig, ok := m.migrations[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	cp := *mig
	return &cp, nil
}

func (m *memMigrationStore) GetLatestProjectWorkspaceMigration(_ context.Context, projectID string) (*store.ProjectWorkspaceMigration, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := len(m.order) - 1; i >= 0; i-- {
		mig := m.migrations[m.order[i]]
		if mig.ProjectID == projectID {
			cp := *mig
			return &cp, nil
		}
	}
	return nil, store.ErrNotFound
}

func (m *memMigrationStore) GetActiveProjectWorkspaceMigration(_ context.Context, projectID string) (*store.ProjectWorkspaceMigration, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, mig := range m.migrations {
		if mig.ProjectID == projectID && store.IsWorkspaceMigrationClaimState(mig.State) {
			cp := *mig
			return &cp, nil
		}
	}
	return nil, store.ErrNotFound
}

func (m *memMigrationStore) UpdateProjectWorkspaceMigration(_ context.Context, mig *store.ProjectWorkspaceMigration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.migrations[mig.ID]; !ok {
		return store.ErrNotFound
	}
	cp := *mig
	m.migrations[mig.ID] = &cp
	return nil
}

func (m *memMigrationStore) CommitProjectWorkspaceMigration(_ context.Context, in store.WorkspaceMigrationCommitInput) (*store.Project, *store.ProjectWorkspaceMigration, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.commitCalls++
	if m.commitErr != nil {
		return nil, nil, m.commitErr
	}
	p, ok := m.projects[in.ProjectID]
	if !ok {
		return nil, nil, store.ErrNotFound
	}
	mig, ok := m.migrations[in.MigrationID]
	if !ok {
		return nil, nil, store.ErrNotFound
	}
	p.GitRemote = in.GitRemote
	if p.Labels == nil {
		p.Labels = map[string]string{}
	}
	for k, v := range in.Labels {
		p.Labels[k] = v
	}
	p.SharedDirs = append(p.SharedDirs, in.AppendSharedDir)
	for _, a := range m.agents {
		if a.ProjectID == in.ProjectID {
			if a.AppliedConfig == nil {
				a.AppliedConfig = &store.AgentAppliedConfig{}
			}
			a.AppliedConfig.Workspace = ""
			a.AppliedConfig.Branch = ""
			a.AppliedConfig.GitClone = in.AgentGitClone
		}
	}
	mig.State = in.FinalState
	mig.Step = in.FinalState
	mig.CompletedAt = in.CompletedAt
	pCopy := *p
	mCopy := *mig
	return &pCopy, &mCopy, nil
}

type faultMover struct {
	OSMover
	moveErr     error
	rollbackErr error
	sameFS      *bool
}

func (f *faultMover) SameFilesystem(src, dstParent string) (bool, error) {
	if f.sameFS != nil {
		return *f.sameFS, nil
	}
	return f.OSMover.SameFilesystem(src, dstParent)
}

func (f *faultMover) Move(ctx context.Context, paths Paths) error {
	if f.moveErr != nil {
		return f.moveErr
	}
	return f.OSMover.Move(ctx, paths)
}

func (f *faultMover) Rollback(ctx context.Context, paths Paths) error {
	if f.rollbackErr != nil {
		return f.rollbackErr
	}
	return f.OSMover.Rollback(ctx, paths)
}

func makeTestService(t *testing.T, ms *memMigrationStore, baseDir string, localBackend bool, mover Mover) (*Service, *store.Project, *int) {
	t.Helper()
	proj := &store.Project{
		ID:   uuid.New().String(),
		Name: "Demo",
		Slug: "demo",
		Labels: map[string]string{
			store.LabelProjectOrigin: store.ProjectOriginHub,
		},
	}
	ms.projects[proj.ID] = proj

	var srcDir, sdParent string
	if localBackend {
		srcDir = filepath.Join(baseDir, "projects", proj.Slug)
		sdParent = filepath.Join(baseDir, "project-configs", proj.Slug+"__"+proj.ID[:8], "shared-dirs")
	} else {
		srcDir = filepath.Join(baseDir, "projects", proj.ID, "workspace")
		sdParent = filepath.Join(baseDir, "projects", proj.ID, "shared-dirs")
	}
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatalf("mkdir src: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "hello.txt"), []byte("hello world"), 0o644); err != nil {
		t.Fatalf("write hello.txt: %v", err)
	}
	if localBackend {
		scionDir := filepath.Join(srcDir, ".scion")
		if err := os.MkdirAll(scionDir, 0o755); err != nil {
			t.Fatalf("mkdir .scion: %v", err)
		}
		if err := os.WriteFile(filepath.Join(scionDir, "settings.yaml"), []byte("hub: true\n"), 0o644); err != nil {
			t.Fatalf("write settings.yaml: %v", err)
		}
	}

	published := 0
	svc := NewService(Deps{
		Projects:   ms,
		Agents:     ms,
		Migrations: ms,
		ResolvePaths: func(_ context.Context, _ *store.Project, preserveAs string) (Paths, error) {
			return Paths{
				Source:           srcDir,
				Dest:             filepath.Join(sdParent, preserveAs),
				SharedDirsParent: sdParent,
				LocalBackend:     localBackend,
				OwnerUID:         os.Getuid(),
				OwnerGID:         os.Getgid(),
			}, nil
		},
		ValidateGitRemote: func(r string) string {
			if !strings.HasPrefix(r, "https://") {
				return "invalid remote"
			}
			return ""
		},
		DeriveGitConfig: func(remote, branch string) (string, map[string]string, *api.GitCloneConfig) {
			depth := 1
			return remote, map[string]string{
					store.LabelWorkspaceMode: store.WorkspaceModePerAgent,
					store.LabelCloneURL:      remote + ".git",
					store.LabelSourceURL:     remote,
					store.LabelDefaultBranch: branch,
				}, &api.GitCloneConfig{
					URL:    remote + ".git",
					Branch: branch,
					Depth:  &depth,
				}
		},
		PublishProjectUpdated: func(_ context.Context, _ *store.Project) { published++ },
		Mover:                 mover,
		SyncExecution:         true,
	})
	return svc, proj, &published
}

func TestValidateRequest(t *testing.T) {
	r := Request{TargetMode: "worktree-per-agent"}
	if err := ValidateRequest(&r); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("bad targetMode err = %v", err)
	}
	r = Request{TargetMode: "clone-per-agent", Reincarnate: "running"}
	if err := ValidateRequest(&r); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("reincarnate=running err = %v", err)
	}
	r = Request{TargetMode: "clone-per-agent", PreserveAs: "BAD_NAME"}
	if err := ValidateRequest(&r); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("bad preserveAs err = %v", err)
	}
	r = Request{TargetMode: "clone-per-agent", GitRemote: "https://github.com/org/repo"}
	if err := ValidateRequest(&r); err != nil {
		t.Fatalf("valid request err = %v", err)
	}
	if r.DefaultBranch != "main" || r.PreserveAs != "orig-workspace" || r.Reincarnate != "none" {
		t.Fatalf("defaults not applied: %+v", r)
	}
}

func TestService_HappyPathSharedBackend_OpenFileSurvivesRename(t *testing.T) {
	ctx := context.Background()
	ms := newMemStore()
	tmp := t.TempDir()
	svc, proj, published := makeTestService(t, ms, tmp, false, nil)

	// Add one stopped agent and one running agent on docker.
	agStopped := &store.Agent{
		ID: uuid.New().String(), Slug: "stopped-ag", ProjectID: proj.ID,
		Phase: string(state.PhaseStopped),
		AppliedConfig: &store.AgentAppliedConfig{
			Workspace: filepath.Join(tmp, "projects", proj.ID, "workspace"),
		},
	}
	agRunning := &store.Agent{
		ID: uuid.New().String(), Slug: "running-ag", ProjectID: proj.ID,
		Phase: string(state.PhaseRunning), Runtime: "docker",
		AppliedConfig: &store.AgentAppliedConfig{
			Workspace: filepath.Join(tmp, "projects", proj.ID, "workspace"),
		},
	}
	ms.agents[agStopped.ID] = agStopped
	ms.agents[agRunning.ID] = agRunning

	// DryRun has no side effects.
	dry, err := svc.DryRun(ctx, proj, "u1", Request{
		TargetMode: "clone-per-agent",
		GitRemote:  "https://github.com/org/repo",
		DryRun:     true,
	})
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if len(ms.migrations) != 0 {
		t.Fatalf("DryRun created migration row")
	}
	hasRunningWarn := false
	for _, c := range dry.Preflight {
		if c.Check == CheckRunningAgents && c.Status == CheckStatusWarn {
			hasRunningWarn = true
		}
		if c.Status == CheckStatusBlock {
			t.Fatalf("unexpected block in dryRun: %+v", c)
		}
	}
	if !hasRunningWarn {
		t.Fatalf("expected running_agents warn, got %+v", dry.Preflight)
	}

	// Hold an open file handle inside the workspace across the rename to verify
	// POSIX inode continuity (running-agent mount behavior).
	srcFile := filepath.Join(tmp, "projects", proj.ID, "workspace", "live.txt")
	f, err := os.OpenFile(srcFile, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatalf("open live.txt: %v", err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.WriteString("before\n"); err != nil {
		t.Fatalf("write before: %v", err)
	}

	// Execute migration.
	res, err := svc.Start(ctx, proj, "u1", Request{
		TargetMode: "clone-per-agent",
		GitRemote:  "https://github.com/org/repo",
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if res.Migration.State != store.WorkspaceMigrationStateCompleted {
		t.Fatalf("state = %q, want completed (err=%s: %s)", res.Migration.State, res.Migration.ErrorCode, res.Migration.ErrorDetail)
	}
	if *published != 1 {
		t.Fatalf("published = %d, want 1", *published)
	}

	// Writing to the open fd after rename lands in orig-workspace/live.txt!
	if _, err := f.WriteString("after\n"); err != nil {
		t.Fatalf("write after rename: %v", err)
	}
	destDir := filepath.Join(tmp, "projects", proj.ID, "shared-dirs", "orig-workspace")
	gotLive, err := os.ReadFile(filepath.Join(destDir, "live.txt"))
	if err != nil || string(gotLive) != "before\nafter\n" {
		t.Fatalf("live.txt in orig-workspace = (%q, %v)", string(gotLive), err)
	}
	gotHello, err := os.ReadFile(filepath.Join(destDir, "hello.txt"))
	if err != nil || string(gotHello) != "hello world" {
		t.Fatalf("hello.txt in orig-workspace = (%q, %v)", string(gotHello), err)
	}

	// Verify top-level leaf mode has setgid 02775.
	info, err := os.Stat(destDir)
	if err != nil {
		t.Fatalf("stat dest: %v", err)
	}
	if info.Mode()&os.ModeSetgid == 0 {
		t.Fatalf("expected setgid on %s, mode=%v", destDir, info.Mode())
	}

	// Both agents were rewritten.
	for _, ag := range []*store.Agent{agStopped, agRunning} {
		if ag.AppliedConfig.Workspace != "" || ag.AppliedConfig.GitClone == nil || ag.AppliedConfig.GitClone.URL != "https://github.com/org/repo.git" {
			t.Fatalf("agent %s not rewritten: %+v", ag.Slug, ag.AppliedConfig)
		}
	}
}

func TestService_HappyPathLocalBackend_RestoresDotScion(t *testing.T) {
	ctx := context.Background()
	ms := newMemStore()
	tmp := t.TempDir()
	svc, proj, _ := makeTestService(t, ms, tmp, true, nil)

	res, err := svc.Start(ctx, proj, "u1", Request{
		TargetMode: "clone-per-agent",
		GitRemote:  "https://github.com/org/repo",
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if res.Migration.State != store.WorkspaceMigrationStateCompleted {
		t.Fatalf("state = %q, want completed (%s)", res.Migration.State, res.Migration.ErrorDetail)
	}

	// User file is in orig-workspace; .scion is NOT in orig-workspace and IS back in projects/<slug>/.scion.
	destDir := filepath.Join(tmp, "project-configs", proj.Slug+"__"+proj.ID[:8], "shared-dirs", "orig-workspace")
	if _, err := os.Stat(filepath.Join(destDir, "hello.txt")); err != nil {
		t.Fatalf("hello.txt missing in orig-workspace: %v", err)
	}
	if _, err := os.Stat(filepath.Join(destDir, ".scion")); !os.IsNotExist(err) {
		t.Fatalf(".scion should not remain inside orig-workspace, err=%v", err)
	}
	restoredSettings := filepath.Join(tmp, "projects", proj.Slug, ".scion", "settings.yaml")
	if _, err := os.Stat(restoredSettings); err != nil {
		t.Fatalf(".scion/settings.yaml not restored to local project dir: %v", err)
	}
}

func TestService_RollbackOnCommitFaultAndNeedsAttention(t *testing.T) {
	ctx := context.Background()
	ms := newMemStore()
	tmp := t.TempDir()
	ms.commitErr = errors.New("injected DB commit fault")
	svc, proj, _ := makeTestService(t, ms, tmp, true, nil)

	res, err := svc.Start(ctx, proj, "u1", Request{
		TargetMode: "clone-per-agent",
		GitRemote:  "https://github.com/org/repo",
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if res.Migration.State != store.WorkspaceMigrationStateFailed || res.Migration.ErrorCode != "commit_failed" {
		t.Fatalf("got state=%q code=%q, want failed/commit_failed", res.Migration.State, res.Migration.ErrorCode)
	}
	// Original workspace and .scion must be restored on disk, and claim released.
	srcDir := filepath.Join(tmp, "projects", proj.Slug)
	if _, err := os.Stat(filepath.Join(srcDir, "hello.txt")); err != nil {
		t.Fatalf("hello.txt not restored after commit rollback: %v", err)
	}
	if _, err := os.Stat(filepath.Join(srcDir, ".scion", "settings.yaml")); err != nil {
		t.Fatalf(".scion not restored after commit rollback: %v", err)
	}
	if _, err := ms.GetActiveProjectWorkspaceMigration(ctx, proj.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("claim should be released after clean rollback, got err=%v", err)
	}

	// Now inject both commit fault and rollback fault -> needs_attention with claim held.
	fm := &faultMover{rollbackErr: errors.New("injected rollback EIO")}
	svc2, proj2, _ := makeTestService(t, ms, t.TempDir(), false, fm)
	res2, err := svc2.Start(ctx, proj2, "u1", Request{
		TargetMode: "clone-per-agent",
		GitRemote:  "https://github.com/org/repo",
	})
	if err != nil {
		t.Fatalf("Start 2: %v", err)
	}
	if res2.Migration.State != store.WorkspaceMigrationStateNeedsAttention {
		t.Fatalf("state = %q, want needs_attention", res2.Migration.State)
	}
	if !strings.Contains(res2.Migration.ErrorDetail, "source=") || !strings.Contains(res2.Migration.ErrorDetail, "dest=") {
		t.Fatalf("needs_attention detail missing paths: %q", res2.Migration.ErrorDetail)
	}
	if active, err := ms.GetActiveProjectWorkspaceMigration(ctx, proj2.ID); err != nil || active.ID != res2.Migration.ID {
		t.Fatalf("claim must remain held in needs_attention: active=%+v err=%v", active, err)
	}
}

func TestService_PreflightBlocksAndIdempotentReplay(t *testing.T) {
	ctx := context.Background()
	ms := newMemStore()
	tmp := t.TempDir()
	svc, proj, _ := makeTestService(t, ms, tmp, false, nil)

	// Transitioning agent blocks.
	ms.agents["a1"] = &store.Agent{ID: "a1", Slug: "starting-ag", ProjectID: proj.ID, Phase: string(state.PhaseStarting)}
	res, err := svc.Start(ctx, proj, "u1", Request{TargetMode: "clone-per-agent", GitRemote: "https://github.com/org/repo"})
	if !errors.Is(err, ErrPreflightBlocked) || res.Preflight.BlockCode != CheckAgentsTransitioning {
		t.Fatalf("transitioning agent: err=%v code=%q", err, res.Preflight.BlockCode)
	}

	// Running agent on unsupported runtime (kubernetes) blocks.
	ms.agents["a1"] = &store.Agent{ID: "a1", Slug: "k8s-ag", ProjectID: proj.ID, Phase: string(state.PhaseRunning), Runtime: "kubernetes"}
	res, err = svc.Start(ctx, proj, "u1", Request{TargetMode: "clone-per-agent", GitRemote: "https://github.com/org/repo"})
	if !errors.Is(err, ErrPreflightBlocked) || res.Preflight.BlockCode != CheckRunningUnsupportedRuntime {
		t.Fatalf("unsupported runtime: err=%v code=%q", err, res.Preflight.BlockCode)
	}
	// Running agent with empty/unknown runtime also blocks (default-deny).
	ms.agents["a1"] = &store.Agent{ID: "a1", Slug: "unknown-rt-ag", ProjectID: proj.ID, Phase: string(state.PhaseRunning), Runtime: ""}
	res, err = svc.Start(ctx, proj, "u1", Request{TargetMode: "clone-per-agent", GitRemote: "https://github.com/org/repo"})
	if !errors.Is(err, ErrPreflightBlocked) || res.Preflight.BlockCode != CheckRunningUnsupportedRuntime {
		t.Fatalf("empty runtime default-deny: err=%v code=%q", err, res.Preflight.BlockCode)
	}
	delete(ms.agents, "a1")

	// Pre-existing active migration with same params -> idempotent replay.
	now := time.Now().UTC()
	active := &store.ProjectWorkspaceMigration{
		ID: uuid.New().String(), ProjectID: proj.ID,
		FromMode: "shared-plain", ToMode: "clone-per-agent",
		GitRemote: "https://github.com/org/repo", DefaultBranch: "main",
		PreserveAs: "orig-workspace", ReincarnateScope: "none",
		State: store.WorkspaceMigrationStateMoving, CreatedAt: now, UpdatedAt: now,
	}
	if err := ms.CreateProjectWorkspaceMigration(ctx, active); err != nil {
		t.Fatalf("seed active: %v", err)
	}
	replayRes, err := svc.Start(ctx, proj, "u1", Request{TargetMode: "clone-per-agent", GitRemote: "https://github.com/org/repo"})
	if err != nil || !replayRes.Replay || replayRes.Migration.ID != active.ID {
		t.Fatalf("idempotent replay: res=%+v err=%v", replayRes, err)
	}

	// Active migration with different params -> 409 migration_active.
	diffRes, err := svc.Start(ctx, proj, "u1", Request{TargetMode: "clone-per-agent", GitRemote: "https://github.com/org/other"})
	if !errors.Is(err, ErrPreflightBlocked) || diffRes.Preflight.BlockCode != CheckMigrationActive {
		t.Fatalf("different params while active: res=%+v err=%v", diffRes, err)
	}
}
