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
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type memMigrationStore struct {
	mu            sync.Mutex
	projects      map[string]*store.Project
	agents        map[string]*store.Agent
	migrations    map[string]*store.ProjectWorkspaceMigration
	order         []string
	commitErr     error
	commitThenErr error // applies commit to store, then returns error
	onCreateClaim func()
	commitCalls   int
	renewCalls    int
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
	hook := m.onCreateClaim
	if hook != nil {
		m.mu.Unlock()
		hook()
		m.mu.Lock()
	}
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
	cp.Reincarnations = append([]store.WorkspaceMigrationReincarnation(nil), mig.Reincarnations...)
	m.migrations[mig.ID] = &cp
	return nil
}

func (m *memMigrationStore) UpdateOwnedProjectWorkspaceMigration(_ context.Context, id, expectedLeaseOwner string, upd store.WorkspaceMigrationStateUpdate) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	mig, ok := m.migrations[id]
	if !ok {
		return false, nil
	}
	if mig.LeaseOwner != expectedLeaseOwner {
		return false, nil
	}
	mig.State = upd.State
	mig.Step = upd.Step
	mig.ErrorCode = upd.ErrorCode
	mig.ErrorDetail = upd.ErrorDetail
	if upd.CompletedAt != nil {
		t := *upd.CompletedAt
		mig.CompletedAt = &t
	} else {
		mig.CompletedAt = nil
	}
	if upd.ClearLease {
		mig.LeaseOwner = ""
		mig.LeaseExpiresAt = nil
	}
	if upd.SetReincarnations {
		mig.Reincarnations = append([]store.WorkspaceMigrationReincarnation(nil), upd.Reincarnations...)
	}
	return true, nil
}

func isResumableState(st string) bool {
	for _, s := range store.WorkspaceMigrationResumableStates() {
		if s == st {
			return true
		}
	}
	return false
}

func (m *memMigrationStore) HasActiveProjectWorkspaceMigrations(_ context.Context) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, mig := range m.migrations {
		if isResumableState(mig.State) {
			return true, nil
		}
	}
	return false, nil
}

func (m *memMigrationStore) ListExpiredProjectWorkspaceMigrations(_ context.Context, now time.Time, limit int) ([]*store.ProjectWorkspaceMigration, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if limit <= 0 {
		limit = DefaultReconcileBatchLimit
	}
	var out []*store.ProjectWorkspaceMigration
	for _, id := range m.order {
		mig := m.migrations[id]
		if !isResumableState(mig.State) {
			continue
		}
		if mig.LeaseExpiresAt == nil || !mig.LeaseExpiresAt.After(now) {
			cp := *mig
			out = append(out, &cp)
			if len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

func (m *memMigrationStore) AcquireProjectWorkspaceMigrationLease(_ context.Context, id, leaseOwner string, now, expiresAt time.Time) (*store.ProjectWorkspaceMigration, bool, error) {
	if leaseOwner == "" {
		return nil, false, store.ErrInvalidInput
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	mig, ok := m.migrations[id]
	if !ok || !isResumableState(mig.State) {
		return nil, false, nil
	}
	if mig.LeaseExpiresAt != nil && mig.LeaseExpiresAt.After(now) {
		return nil, false, nil
	}
	mig.LeaseOwner = leaseOwner
	exp := expiresAt.UTC()
	mig.LeaseExpiresAt = &exp
	mig.UpdatedAt = now.UTC()
	cp := *mig
	return &cp, true, nil
}

func isLeaseHeldState(st string) bool {
	return isResumableState(st) || st == store.WorkspaceMigrationStateReincarnating
}

func (m *memMigrationStore) RenewProjectWorkspaceMigrationLease(_ context.Context, id, leaseOwner string, expiresAt time.Time) (bool, error) {
	if leaseOwner == "" {
		return false, store.ErrInvalidInput
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	mig, ok := m.migrations[id]
	if !ok || !isLeaseHeldState(mig.State) || mig.LeaseOwner != leaseOwner {
		return false, nil
	}
	exp := expiresAt.UTC()
	mig.LeaseExpiresAt = &exp
	m.renewCalls++
	return true, nil
}

func (m *memMigrationStore) TransitionNeedsAttentionWorkspaceMigration(_ context.Context, id, toState, leaseOwner string, leaseExpiresAt, completedAt *time.Time, errorCode, errorDetail string) (*store.ProjectWorkspaceMigration, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	mig, ok := m.migrations[id]
	if !ok || mig.State != store.WorkspaceMigrationStateNeedsAttention {
		return nil, false, nil
	}
	mig.State = toState
	mig.Step = toState
	mig.LeaseOwner = leaseOwner
	if leaseExpiresAt != nil {
		exp := leaseExpiresAt.UTC()
		mig.LeaseExpiresAt = &exp
	} else {
		mig.LeaseExpiresAt = nil
	}
	if completedAt != nil {
		c := completedAt.UTC()
		mig.CompletedAt = &c
	} else {
		mig.CompletedAt = nil
	}
	mig.ErrorCode = errorCode
	mig.ErrorDetail = errorDetail
	cp := *mig
	return &cp, true, nil
}

func (m *memMigrationStore) StartProjectWorkspaceMigrationReincarnation(_ context.Context, projectID, migrationID, scope string, now, staleBefore time.Time, leaseOwner string, leaseExpiresAt time.Time) (*store.ProjectWorkspaceMigration, error) {
	if leaseOwner == "" {
		return nil, store.ErrInvalidInput
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	mig, ok := m.migrations[migrationID]
	if !ok || mig.ProjectID != projectID {
		return nil, store.ErrNotFound
	}
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC().Truncate(time.Microsecond)
	abandoned := mig.State == store.WorkspaceMigrationStateReincarnating &&
		((mig.LeaseExpiresAt != nil && !mig.LeaseExpiresAt.After(now)) ||
			(mig.LeaseExpiresAt == nil && !staleBefore.IsZero() && mig.UpdatedAt.Before(staleBefore)))
	allowed := mig.State == store.WorkspaceMigrationStateCompleted ||
		mig.State == store.WorkspaceMigrationStateCompletedWithWarnings ||
		abandoned
	if !allowed {
		return nil, store.ErrVersionConflict
	}
	mig.State = store.WorkspaceMigrationStateReincarnating
	mig.Step = store.WorkspaceMigrationStateReincarnating
	mig.ReincarnateScope = scope
	mig.ErrorCode = ""
	mig.ErrorDetail = ""
	mig.LeaseOwner = leaseOwner
	if !leaseExpiresAt.IsZero() {
		t := leaseExpiresAt.UTC().Truncate(time.Microsecond)
		mig.LeaseExpiresAt = &t
	} else {
		mig.LeaseExpiresAt = nil
	}
	mig.UpdatedAt = now
	cp := *mig
	cp.Reincarnations = append([]store.WorkspaceMigrationReincarnation(nil), mig.Reincarnations...)
	return &cp, nil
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
	if in.LeaseOwner != "" && mig.LeaseOwner != in.LeaseOwner {
		return nil, nil, store.ErrVersionConflict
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
	if in.FinalState != store.WorkspaceMigrationStateReincarnating {
		mig.LeaseOwner = ""
		mig.LeaseExpiresAt = nil
	}
	if in.ErrorCode != "" {
		mig.ErrorCode = in.ErrorCode
	}
	if in.ErrorDetail != "" {
		mig.ErrorDetail = in.ErrorDetail
	}
	mig.CompletedAt = in.CompletedAt
	if m.commitThenErr != nil {
		return nil, nil, m.commitThenErr
	}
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

func (f *faultMover) Move(ctx context.Context, paths Paths) (bool, error) {
	if f.moveErr != nil {
		return false, f.moveErr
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
	r = Request{TargetMode: "clone-per-agent", Reincarnate: "invalid"}
	if err := ValidateRequest(&r); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("reincarnate=invalid err = %v", err)
	}
	for _, scope := range []string{"none", "running", "all"} {
		r = Request{TargetMode: "clone-per-agent", Reincarnate: scope}
		if err := ValidateRequest(&r); err != nil {
			t.Fatalf("reincarnate=%s err = %v", scope, err)
		}
	}
	r = Request{TargetMode: "clone-per-agent", PreserveAs: "BAD_NAME"}
	if err := ValidateRequest(&r); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("bad preserveAs err = %v", err)
	}
	for _, badBranch := range []string{
		"*", "main..dev", "-flag", "feat/a b", "/main", "main/", "a@{0}", "a//b",
		"main.", "main.lock", "@", "main\x00x", "main\x7fx", "bad\xffutf8",
		"feature/café", "发布/v1", "HEAD",
		"0123456789abcdef0123456789abcdef01234567",
		"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"a/.b", "a.lock/b", ".hidden", "_leading", "feat!name",
		strings.Repeat("a", 201),
	} {
		rb := Request{TargetMode: "clone-per-agent", DefaultBranch: badBranch}
		if err := ValidateRequest(&rb); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("bad defaultBranch %q: err = %v, want ErrInvalidRequest", badBranch, err)
		}
	}
	for _, goodBranch := range []string{"release/v1.2", "main", "feat/a_b-1"} {
		rg := Request{TargetMode: "clone-per-agent", DefaultBranch: goodBranch, GitRemote: "https://github.com/org/repo"}
		if err := ValidateRequest(&rg); err != nil {
			t.Fatalf("valid defaultBranch %q err = %v", goodBranch, err)
		}
	}
	r = Request{TargetMode: "clone-per-agent", GitRemote: "https://github.com/org/repo"}
	if err := ValidateRequest(&r); err != nil {
		t.Fatalf("valid request err = %v", err)
	}
	if r.DefaultBranch != "" || r.PreserveAs != "orig-workspace" || r.Reincarnate != "none" {
		t.Fatalf("defaults not applied: %+v", r)
	}
}

func TestService_HappyPathSharedBackend_OpenFileSurvivesRename(t *testing.T) {
	ctx := context.Background()
	ms := newMemStore()
	tmp := t.TempDir()
	svc, proj, published := makeTestService(t, ms, tmp, false, nil)
	// Simulate an allowlisted runtime on a Linux broker for the running-agent happy path.
	svc.deps.SupportedRunningRuntimes = map[string]bool{"docker": true}
	svc.deps.BrokerOS = func(string) string { return "linux" }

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

	// User file is in orig-workspace; .scion is left in orig-workspace (always-copy,
	// #11012) so running container mounts stay attached, and is copied to projects/<slug>/.scion.
	destDir := filepath.Join(tmp, "project-configs", proj.Slug+"__"+proj.ID[:8], "shared-dirs", "orig-workspace")
	if _, err := os.Stat(filepath.Join(destDir, "hello.txt")); err != nil {
		t.Fatalf("hello.txt missing in orig-workspace: %v", err)
	}
	if _, err := os.Stat(filepath.Join(destDir, ".scion", "settings.yaml")); err != nil {
		t.Fatalf(".scion/settings.yaml should remain in orig-workspace under always-copy, err=%v", err)
	}
	restoredSettings := filepath.Join(tmp, "projects", proj.Slug, ".scion", "settings.yaml")
	if _, err := os.Stat(restoredSettings); err != nil {
		t.Fatalf(".scion/settings.yaml not copied to local project dir: %v", err)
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

	// Running agent on any unverified runtime (default empty allowlist) blocks.
	for _, rt := range []string{"docker", "kubernetes", ""} {
		ms.agents["a1"] = &store.Agent{ID: "a1", Slug: "rt-ag", ProjectID: proj.ID, Phase: string(state.PhaseRunning), Runtime: rt}
		res, err = svc.Start(ctx, proj, "u1", Request{TargetMode: "clone-per-agent", GitRemote: "https://github.com/org/repo"})
		if !errors.Is(err, ErrPreflightBlocked) || res.Preflight.BlockCode != CheckRunningUnsupportedRuntime {
			t.Fatalf("runtime %q default-deny: err=%v code=%q", rt, err, res.Preflight.BlockCode)
		}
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

// TestService_ReincarnationInFlightBlockedInPreflightAndRecheck verifies that
// an agent with ReincarnationState=pending blocks preflight with
// agents_transitioning, and one that becomes pending between preflight and the
// post-claim recheck fails the migration with agents_transitioning and no move.
func TestService_ReincarnationInFlightBlockedInPreflightAndRecheck(t *testing.T) {
	ctx := context.Background()
	ms := newMemStore()
	tmp := t.TempDir()
	svc, proj, _ := makeTestService(t, ms, tmp, false, nil)

	// (a) ReincarnationState=pending during preflight -> blocked.
	ag := &store.Agent{
		ID:                 "ag-reinc",
		Slug:               "reinc-ag",
		ProjectID:          proj.ID,
		Phase:              string(state.PhaseStopped),
		ReincarnationState: store.ReincarnationStatePending,
	}
	ms.agents[ag.ID] = ag
	res, err := svc.Start(ctx, proj, "u1", Request{TargetMode: "clone-per-agent", GitRemote: "https://github.com/org/repo"})
	if !errors.Is(err, ErrPreflightBlocked) || res.Preflight.BlockCode != CheckAgentsTransitioning {
		t.Fatalf("preflight pending reincarnation: err=%v code=%q", err, res.Preflight.BlockCode)
	}

	// (b) Stopped during preflight, flipped to ReincarnationState=pending before recheck.
	ag.ReincarnationState = ""
	ms.onCreateClaim = func() {
		ms.mu.Lock()
		defer ms.mu.Unlock()
		ms.agents[ag.ID].ReincarnationState = store.ReincarnationStatePending
	}
	res, err = svc.Start(ctx, proj, "u1", Request{TargetMode: "clone-per-agent", GitRemote: "https://github.com/org/repo"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if res.Migration.State != store.WorkspaceMigrationStateFailed || res.Migration.ErrorCode != CheckAgentsTransitioning {
		t.Fatalf("recheck pending reincarnation: state=%q code=%q, want failed/agents_transitioning", res.Migration.State, res.Migration.ErrorCode)
	}
	// Workspace must remain untouched on disk.
	srcFile := filepath.Join(tmp, "projects", proj.ID, "workspace", "hello.txt")
	if _, statErr := os.Stat(srcFile); statErr != nil {
		t.Fatalf("workspace moved despite recheck failure: %v", statErr)
	}
}

// TestService_RecheckEnforcesRuntimeGateAndStopQueued verifies that:
// (a) a stopped agent flipped to running on an unverified runtime before the
// post-claim recheck fails with running_unsupported_runtime and no move;
// (b) a stopped agent with ContainerStatus=stop_queued blocks preflight with
// running_unsupported_runtime.
func TestService_RecheckEnforcesRuntimeGateAndStopQueued(t *testing.T) {
	ctx := context.Background()
	ms := newMemStore()
	tmp := t.TempDir()
	svc, proj, _ := makeTestService(t, ms, tmp, false, nil)

	// (a) Stopped at preflight, becomes running (docker) before post-claim recheck.
	ag := &store.Agent{
		ID:        "ag-r2a",
		Slug:      "r2a-ag",
		ProjectID: proj.ID,
		Phase:     string(state.PhaseStopped),
		Runtime:   "docker",
	}
	ms.agents[ag.ID] = ag
	ms.onCreateClaim = func() {
		ms.mu.Lock()
		defer ms.mu.Unlock()
		ms.agents[ag.ID].Phase = string(state.PhaseRunning)
	}
	res, err := svc.Start(ctx, proj, "u1", Request{TargetMode: "clone-per-agent", GitRemote: "https://github.com/org/repo"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if res.Migration.State != store.WorkspaceMigrationStateFailed || res.Migration.ErrorCode != CheckRunningUnsupportedRuntime {
		t.Fatalf("recheck running docker: state=%q code=%q, want failed/running_unsupported_runtime", res.Migration.State, res.Migration.ErrorCode)
	}
	srcFile := filepath.Join(tmp, "projects", proj.ID, "workspace", "hello.txt")
	if _, statErr := os.Stat(srcFile); statErr != nil {
		t.Fatalf("workspace moved despite recheck runtime block: %v", statErr)
	}

	// (b) Stopped agent with ContainerStatus=stop_queued blocks preflight with running_unsupported_runtime.
	ms.onCreateClaim = nil
	ms.agents[ag.ID] = &store.Agent{
		ID:              "ag-r2a",
		Slug:            "r2a-ag",
		ProjectID:       proj.ID,
		Phase:           string(state.PhaseStopped),
		ContainerStatus: store.ContainerStatusStopQueued,
		Runtime:         "docker",
	}
	res, err = svc.Start(ctx, proj, "u1", Request{TargetMode: "clone-per-agent", GitRemote: "https://github.com/org/repo"})
	if !errors.Is(err, ErrPreflightBlocked) || res.Preflight.BlockCode != CheckRunningUnsupportedRuntime {
		t.Fatalf("stop_queued preflight: err=%v code=%q, want ErrPreflightBlocked/running_unsupported_runtime", err, res.Preflight.BlockCode)
	}
}

// TestService_PreRenameDestConflictDoesNotRollbackForeignDir verifies that
// if Dest is created between preflight and Move, Move fails with moved=false
// and the migration goes straight to failed without touching either Source or
// the foreign Dest.
func TestService_PreRenameDestConflictDoesNotRollbackForeignDir(t *testing.T) {
	ctx := context.Background()
	ms := newMemStore()
	tmp := t.TempDir()
	svc, proj, _ := makeTestService(t, ms, tmp, false, nil)

	destDir := filepath.Join(tmp, "projects", proj.ID, "shared-dirs", "orig-workspace")
	ms.onCreateClaim = func() {
		_ = os.MkdirAll(destDir, 0o755)
		_ = os.WriteFile(filepath.Join(destDir, "foreign.txt"), []byte("foreign data"), 0o644)
	}

	res, err := svc.Start(ctx, proj, "u1", Request{TargetMode: "clone-per-agent", GitRemote: "https://github.com/org/repo"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if res.Migration.State != store.WorkspaceMigrationStateFailed || res.Migration.ErrorCode != "move_failed" {
		t.Fatalf("state=%q code=%q, want failed/move_failed (not needs_attention)", res.Migration.State, res.Migration.ErrorCode)
	}
	// Claim must be released, and both Source and foreign Dest must be intact.
	if _, err := ms.GetActiveProjectWorkspaceMigration(ctx, proj.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("claim should be released, got err=%v", err)
	}
	if got, err := os.ReadFile(filepath.Join(tmp, "projects", proj.ID, "workspace", "hello.txt")); err != nil || string(got) != "hello world" {
		t.Fatalf("source altered: (%q, %v)", string(got), err)
	}
	if got, err := os.ReadFile(filepath.Join(destDir, "foreign.txt")); err != nil || string(got) != "foreign data" {
		t.Fatalf("foreign dest altered: (%q, %v)", string(got), err)
	}
}

// TestService_CommitErrorAfterApplyDoesNotRollback verifies that
// if CommitProjectWorkspaceMigration returns an error after the DB commit
// already persisted completed, execute re-reads the row and does not roll back.
func TestService_CommitErrorAfterApplyDoesNotRollback(t *testing.T) {
	ctx := context.Background()
	ms := newMemStore()
	tmp := t.TempDir()
	ms.commitThenErr = errors.New("connection reset after COMMIT")
	svc, proj, published := makeTestService(t, ms, tmp, false, nil)

	res, err := svc.Start(ctx, proj, "u1", Request{TargetMode: "clone-per-agent", GitRemote: "https://github.com/org/repo"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if res.Migration.State != store.WorkspaceMigrationStateCompleted {
		t.Fatalf("state=%q, want completed", res.Migration.State)
	}
	if *published != 1 {
		t.Fatalf("published=%d, want 1", *published)
	}
	destFile := filepath.Join(tmp, "projects", proj.ID, "shared-dirs", "orig-workspace", "hello.txt")
	if got, err := os.ReadFile(destFile); err != nil || string(got) != "hello world" {
		t.Fatalf("workspace was wrongly rolled back: (%q, %v)", string(got), err)
	}
}

// TestService_FailedDeletionDetailAndProjectSlugChangeRecheck verifies
// distinct detail text for failed/held deletions and that a project slug
// change between preflight and claim recheck fails with no move.
func TestService_FailedDeletionDetailAndProjectSlugChangeRecheck(t *testing.T) {
	ctx := context.Background()
	ms := newMemStore()
	tmp := t.TempDir()
	svc, proj, _ := makeTestService(t, ms, tmp, false, nil)

	// Failed deletion gets distinct detail (not "retry once settled").
	ms.agents["a-del"] = &store.Agent{
		ID:            "a-del",
		Slug:          "stuck-ag",
		ProjectID:     proj.ID,
		Phase:         string(state.PhaseStopped),
		DeletionState: "failed",
	}
	res, err := svc.Start(ctx, proj, "u1", Request{TargetMode: "clone-per-agent", GitRemote: "https://github.com/org/repo"})
	if !errors.Is(err, ErrPreflightBlocked) || res.Preflight.BlockCode != CheckAgentsTransitioning {
		t.Fatalf("failed deletion block: err=%v code=%q", err, res.Preflight.BlockCode)
	}
	for _, c := range res.Preflight.Checks {
		if c.Check == CheckAgentsTransitioning {
			if strings.Contains(c.Detail, "retry once settled") || !strings.Contains(c.Detail, "failed/held deletion") {
				t.Fatalf("unexpected failed-deletion detail: %q", c.Detail)
			}
		}
	}
	delete(ms.agents, "a-del")

	// Slug renamed between preflight and post-claim recheck -> fails with no move.
	projSnap := *proj
	ms.onCreateClaim = func() {
		ms.mu.Lock()
		defer ms.mu.Unlock()
		ms.projects[proj.ID].Slug = "demo-renamed"
	}
	res, err = svc.Start(ctx, &projSnap, "u1", Request{TargetMode: "clone-per-agent", GitRemote: "https://github.com/org/repo"})
	if err != nil {
		t.Fatalf("Start after slug rename: %v", err)
	}
	if res.Migration.State != store.WorkspaceMigrationStateFailed || res.Migration.ErrorCode != "project_changed" {
		t.Fatalf("slug-change recheck: state=%q code=%q, want failed/project_changed", res.Migration.State, res.Migration.ErrorCode)
	}
	if _, statErr := os.Stat(filepath.Join(tmp, "projects", proj.ID, "workspace", "hello.txt")); statErr != nil {
		t.Fatalf("workspace moved despite slug change: %v", statErr)
	}
}

// TestClassifyAgents_InFlightStartClaimAndLaunchAreTransitioning verifies that
// agents with an active start claim or in-flight async launch are classified as
// transitioning even if their phase already reports running or stopped.
func TestClassifyAgents_InFlightStartClaimAndLaunchAreTransitioning(t *testing.T) {
	allow := map[string]bool{"docker": true}
	cls := classifyAgents([]store.Agent{
		{
			ID:           "a-claim",
			Slug:         "ag-claim",
			Phase:        string(state.PhaseRunning),
			Runtime:      "docker",
			StartClaimID: "claim-123",
		},
		{
			ID:          "a-launch",
			Slug:        "ag-launch",
			Phase:       string(state.PhaseCreated),
			Runtime:     "docker",
			LaunchState: "active",
		},
	}, allow, nil)
	if len(cls.transitioning) != 2 || cls.transitioning[0] != "ag-claim" || cls.transitioning[1] != "ag-launch" {
		t.Fatalf("transitioning = %v, want [ag-claim ag-launch]", cls.transitioning)
	}
	if len(cls.running) != 0 {
		t.Fatalf("running = %v, want empty", cls.running)
	}
}

// TestService_PreserveDirConflictBetweenPreflightAndClaim verifies that if a
// shared directory matching mig.PreserveAs is declared on the project between
// preflight and claim, execute fails cleanly with preserve_dir_conflict and
// leaves the workspace untouched.
func TestService_PreserveDirConflictBetweenPreflightAndClaim(t *testing.T) {
	ctx := context.Background()
	ms := newMemStore()
	tmp := t.TempDir()
	svc, proj, _ := makeTestService(t, ms, tmp, false, nil)

	projSnap := *proj
	ms.onCreateClaim = func() {
		ms.mu.Lock()
		defer ms.mu.Unlock()
		ms.projects[proj.ID].SharedDirs = append(ms.projects[proj.ID].SharedDirs, api.SharedDir{
			Name:     "orig-workspace",
			ReadOnly: false,
		})
	}
	res, err := svc.Start(ctx, &projSnap, "u1", Request{
		TargetMode: "clone-per-agent",
		GitRemote:  "https://github.com/org/repo",
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if res.Migration.State != store.WorkspaceMigrationStateFailed || res.Migration.ErrorCode != CheckPreserveDirConflict {
		t.Fatalf("state=%q code=%q, want failed/%s", res.Migration.State, res.Migration.ErrorCode, CheckPreserveDirConflict)
	}
	if _, statErr := os.Stat(filepath.Join(tmp, "projects", proj.ID, "workspace", "hello.txt")); statErr != nil {
		t.Fatalf("workspace moved despite preserve_dir_conflict: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(tmp, "projects", proj.ID, "shared-dirs", "orig-workspace")); !os.IsNotExist(statErr) {
		t.Fatalf("preserve destination should not exist, statErr=%v", statErr)
	}
}

// TestSupportedRunningRuntimesForStorage_AllowlistMatrix verifies every row of
// the backend- and broker-OS-aware running-runtime allowlist (design §3,
// ptone/scion#11012 §3):
//   - kubernetes on claim-backed NFSv3 subPath (unchanged from slice 1);
//   - docker & podman on Linux local (explicit or nil default) and Linux NFSv3;
//   - everything else (darwin, unknown/remote broker OS, apple/container,
//     cloudrun, unknown runtime, gke-shared-volume, cloudrun-volume, NFSv4.x,
//     legacy split flags, missing mount_root, incomplete shares) fails closed
//     with running_unsupported_runtime.
func TestSupportedRunningRuntimesForStorage_AllowlistMatrix(t *testing.T) {
	ctx := context.Background()

	localExplicit := &config.V1ProjectStorageConfig{Backend: "local"}
	nfsV3PVDefault := &config.V1ProjectStorageConfig{
		Backend: "nfs",
		NFS: &config.V1NFSConfig{
			MountRoot: "/mnt/nfs",
			Shares:    []config.V1NFSShare{{ID: "s1", PVName: "scion-nfs-pv"}},
		},
	}
	nfsV3Inline := &config.V1ProjectStorageConfig{
		Backend: "nfs",
		NFS: &config.V1NFSConfig{
			MountRoot:    "/mnt/nfs",
			MountOptions: "vers=3,hard",
			Shares:       []config.V1NFSShare{{ID: "s1", Server: "10.0.0.2", Export: "/export"}},
		},
	}
	nfsV3Explicit := &config.V1ProjectStorageConfig{
		Backend: "nfs",
		NFS: &config.V1NFSConfig{
			MountRoot:    "/mnt/nfs",
			MountOptions: "vers=3,hard,nconnect=4",
			Shares:       []config.V1NFSShare{{ID: "s1", PVName: "scion-nfs-pv"}},
		},
	}
	nfsV3Nfsvers := &config.V1ProjectStorageConfig{
		Backend: "nfs",
		NFS: &config.V1NFSConfig{
			MountRoot:    "/mnt/nfs",
			MountOptions: "nfsvers=3,hard",
			Shares:       []config.V1NFSShare{{ID: "s1", PVName: "scion-nfs-pv"}},
		},
	}
	nfsV41 := &config.V1ProjectStorageConfig{
		Backend: "nfs",
		NFS: &config.V1NFSConfig{
			MountRoot:    "/mnt/nfs",
			MountOptions: "vers=4.1,hard",
			Shares:       []config.V1NFSShare{{ID: "s1", Server: "10.0.0.2", Export: "/export"}},
		},
	}
	gkeVolume := &config.V1ProjectStorageConfig{
		Backend:         "gke-shared-volume",
		GKESharedVolume: &config.V1GKESharedVolumeConfig{VolumeName: "v", PVClaimName: "pvc"},
	}
	cloudRunVolume := &config.V1ProjectStorageConfig{
		Backend:        "cloudrun-volume",
		CloudRunVolume: &config.V1CloudRunVolumeConfig{VolumeName: "v"},
	}

	cases := []struct {
		name      string
		runtime   string
		brokerOS  string // "" simulates unknown / remote broker OS
		storage   *config.V1ProjectStorageConfig
		wantAllow bool
	}{
		// --- Kubernetes (unchanged from slice 1) ---
		{
			name:      "kubernetes on NFSv3 default mount options with claim-backed PV (remote/unknown broker OS)",
			runtime:   "kubernetes",
			brokerOS:  "",
			storage:   nfsV3PVDefault,
			wantAllow: true,
		},
		{
			name:      "kubernetes on NFSv3 explicit vers=3 with static PV",
			runtime:   "kubernetes",
			brokerOS:  "",
			storage:   nfsV3Explicit,
			wantAllow: true,
		},
		{
			name:      "kubernetes on NFSv3 explicit nfsvers=3 with static PV",
			runtime:   "kubernetes",
			brokerOS:  "",
			storage:   nfsV3Nfsvers,
			wantAllow: true,
		},
		{
			name:    "kubernetes on NFSv3 with spaces around '=' in mount_options",
			runtime: "kubernetes",
			storage: &config.V1ProjectStorageConfig{
				Backend: "nfs",
				NFS: &config.V1NFSConfig{
					MountRoot:    "/mnt/nfs",
					MountOptions: "vers = 3 , hard",
					Shares:       []config.V1NFSShare{{ID: "s1", PVName: "scion-nfs-pv"}},
				},
			},
			wantAllow: true,
		},
		{
			name:    "kubernetes on NFSv4.1 with spaces around '=' stays denied",
			runtime: "kubernetes",
			storage: &config.V1ProjectStorageConfig{
				Backend: "nfs",
				NFS: &config.V1NFSConfig{
					MountRoot:    "/mnt/nfs",
					MountOptions: "vers = 4.1 , hard",
					Shares:       []config.V1NFSShare{{ID: "s1", PVName: "scion-nfs-pv"}},
				},
			},
			wantAllow: false,
		},
		{
			name:    "kubernetes with whitespace-only mount_options fails closed",
			runtime: "kubernetes",
			storage: &config.V1ProjectStorageConfig{
				Backend: "nfs",
				NFS: &config.V1NFSConfig{
					MountRoot:    "/mnt/nfs",
					MountOptions: "   ",
					Shares:       []config.V1NFSShare{{ID: "s1", PVName: "scion-nfs-pv"}},
				},
			},
			wantAllow: false,
		},
		{
			name:      "kubernetes on inline NFS share without PVName stays denied even with vers=3",
			runtime:   "kubernetes",
			storage:   nfsV3Inline,
			wantAllow: false,
		},
		{
			name:    "kubernetes with mixed PV and inline share fails closed",
			runtime: "kubernetes",
			storage: &config.V1ProjectStorageConfig{
				Backend: "nfs",
				NFS: &config.V1NFSConfig{
					MountRoot:    "/mnt/nfs",
					MountOptions: "vers=3,hard",
					Shares: []config.V1NFSShare{
						{ID: "s1", PVName: "scion-nfs-pv"},
						{ID: "s2", Server: "10.0.0.3", Export: "/export2"},
					},
				},
			},
			wantAllow: false,
		},
		{
			name:    "kubernetes with LegacySharedDirsNFS set fails closed",
			runtime: "kubernetes",
			storage: &config.V1ProjectStorageConfig{
				Backend: "nfs",
				NFS: &config.V1NFSConfig{
					MountRoot:    "/mnt/nfs",
					MountOptions: "vers=3,hard",
					Shares:       []config.V1NFSShare{{ID: "s1", PVName: "scion-nfs-pv"}},
				},
				LegacySharedDirsNFS: &config.V1NFSConfig{MountRoot: "/mnt/legacy"},
			},
			wantAllow: false,
		},
		{
			name:    "kubernetes with LegacySharedDirsLocal set fails closed",
			runtime: "kubernetes",
			storage: &config.V1ProjectStorageConfig{
				Backend: "nfs",
				NFS: &config.V1NFSConfig{
					MountRoot:    "/mnt/nfs",
					MountOptions: "vers=3,hard",
					Shares:       []config.V1NFSShare{{ID: "s1", PVName: "scion-nfs-pv"}},
				},
				LegacySharedDirsLocal: true,
			},
			wantAllow: false,
		},
		{
			name:      "kubernetes with nil storage config fails closed",
			runtime:   "kubernetes",
			brokerOS:  "linux",
			storage:   nil,
			wantAllow: false,
		},
		{
			name:      "kubernetes on local backend stays denied",
			runtime:   "kubernetes",
			brokerOS:  "linux",
			storage:   localExplicit,
			wantAllow: false,
		},
		{
			name:      "kubernetes on gke-shared-volume (Filestore CSI) stays denied",
			runtime:   "kubernetes",
			brokerOS:  "linux",
			storage:   gkeVolume,
			wantAllow: false,
		},
		{
			name:      "kubernetes on cloudrun-volume stays denied",
			runtime:   "kubernetes",
			brokerOS:  "linux",
			storage:   cloudRunVolume,
			wantAllow: false,
		},
		{
			name:      "kubernetes on NFSv4.1 stays denied",
			runtime:   "kubernetes",
			storage:   nfsV41,
			wantAllow: false,
		},
		{
			name:    "kubernetes on nfsvers=4 stays denied",
			runtime: "kubernetes",
			storage: &config.V1ProjectStorageConfig{
				Backend: "nfs",
				NFS: &config.V1NFSConfig{
					MountRoot:    "/mnt/nfs",
					MountOptions: "nfsvers=4,hard",
					Shares:       []config.V1NFSShare{{ID: "s1", PVName: "scion-nfs-pv"}},
				},
			},
			wantAllow: false,
		},
		{
			name:    "kubernetes on custom mount_options omitting vers=3 fails closed",
			runtime: "kubernetes",
			storage: &config.V1ProjectStorageConfig{
				Backend: "nfs",
				NFS: &config.V1NFSConfig{
					MountRoot:    "/mnt/nfs",
					MountOptions: "hard,noatime",
					Shares:       []config.V1NFSShare{{ID: "s1", PVName: "scion-nfs-pv"}},
				},
			},
			wantAllow: false,
		},
		{
			name:    "kubernetes on NFS with no shares fails closed",
			runtime: "kubernetes",
			storage: &config.V1ProjectStorageConfig{
				Backend: "nfs",
				NFS:     &config.V1NFSConfig{MountRoot: "/mnt/nfs"},
			},
			wantAllow: false,
		},
		{
			name:    "kubernetes on NFS with incomplete share fails closed",
			runtime: "kubernetes",
			storage: &config.V1ProjectStorageConfig{
				Backend: "nfs",
				NFS: &config.V1NFSConfig{
					MountRoot: "/mnt/nfs",
					Shares:    []config.V1NFSShare{{ID: "s1"}},
				},
			},
			wantAllow: false,
		},

		// --- Docker & Podman on Linux local + Linux NFSv3 (#11012 §3) ---
		{
			name:      "docker on Linux local explicit allowed",
			runtime:   "docker",
			brokerOS:  "linux",
			storage:   localExplicit,
			wantAllow: true,
		},
		{
			name:      "docker on Linux local default (nil storage) allowed",
			runtime:   "docker",
			brokerOS:  "linux",
			storage:   nil,
			wantAllow: true,
		},
		{
			name:      "podman on Linux local explicit allowed",
			runtime:   "podman",
			brokerOS:  "linux",
			storage:   localExplicit,
			wantAllow: true,
		},
		{
			name:      "docker on Linux NFSv3 (PVName) allowed",
			runtime:   "docker",
			brokerOS:  "linux",
			storage:   nfsV3PVDefault,
			wantAllow: true,
		},
		{
			name:      "docker on Linux NFSv3 (inline Server+Export) allowed",
			runtime:   "docker",
			brokerOS:  "linux",
			storage:   nfsV3Inline,
			wantAllow: true,
		},
		{
			name:      "podman on Linux NFSv3 (PVName) allowed",
			runtime:   "podman",
			brokerOS:  "linux",
			storage:   nfsV3PVDefault,
			wantAllow: true,
		},
		{
			name:      "podman on Linux NFSv3 (inline Server+Export) allowed",
			runtime:   "podman",
			brokerOS:  "linux",
			storage:   nfsV3Inline,
			wantAllow: true,
		},

		// --- Fail-closed OS / remote-broker / backend / runtime cases ---
		{
			name:      "docker on darwin local stays denied",
			runtime:   "docker",
			brokerOS:  "darwin",
			storage:   localExplicit,
			wantAllow: false,
		},
		{
			name:      "podman on darwin local stays denied",
			runtime:   "podman",
			brokerOS:  "darwin",
			storage:   localExplicit,
			wantAllow: false,
		},
		{
			name:      "docker on darwin NFSv3 stays denied",
			runtime:   "docker",
			brokerOS:  "darwin",
			storage:   nfsV3Inline,
			wantAllow: false,
		},
		{
			name:      "docker on local with unknown/remote broker OS fails closed",
			runtime:   "docker",
			brokerOS:  "",
			storage:   localExplicit,
			wantAllow: false,
		},
		{
			name:      "podman on NFSv3 with unknown/remote broker OS fails closed",
			runtime:   "podman",
			brokerOS:  "",
			storage:   nfsV3Inline,
			wantAllow: false,
		},
		{
			name:      "docker on Linux NFSv4.1 stays denied",
			runtime:   "docker",
			brokerOS:  "linux",
			storage:   nfsV41,
			wantAllow: false,
		},
		{
			name:      "podman on Linux NFSv4.1 stays denied",
			runtime:   "podman",
			brokerOS:  "linux",
			storage:   nfsV41,
			wantAllow: false,
		},
		{
			name:     "docker on Linux NFSv3 without MountRoot fails closed",
			runtime:  "docker",
			brokerOS: "linux",
			storage: &config.V1ProjectStorageConfig{
				Backend: "nfs",
				NFS: &config.V1NFSConfig{
					MountOptions: "vers=3,hard",
					Shares:       []config.V1NFSShare{{ID: "s1", Server: "10.0.0.2", Export: "/export"}},
				},
			},
			wantAllow: false,
		},
		{
			name:     "docker on Linux local with LegacySharedDirsNFS fails closed",
			runtime:  "docker",
			brokerOS: "linux",
			storage: &config.V1ProjectStorageConfig{
				Backend:             "local",
				LegacySharedDirsNFS: &config.V1NFSConfig{MountRoot: "/mnt/legacy"},
			},
			wantAllow: false,
		},
		{
			name:     "docker on Linux local with LegacySharedDirsLocal fails closed",
			runtime:  "docker",
			brokerOS: "linux",
			storage: &config.V1ProjectStorageConfig{
				Backend:               "local",
				LegacySharedDirsLocal: true,
			},
			wantAllow: false,
		},
		{
			name:      "docker on Linux gke-shared-volume stays denied",
			runtime:   "docker",
			brokerOS:  "linux",
			storage:   gkeVolume,
			wantAllow: false,
		},
		{
			name:      "podman on Linux cloudrun-volume stays denied",
			runtime:   "podman",
			brokerOS:  "linux",
			storage:   cloudRunVolume,
			wantAllow: false,
		},
		{
			name:      "docker on Linux unknown storage backend fails closed",
			runtime:   "docker",
			brokerOS:  "linux",
			storage:   &config.V1ProjectStorageConfig{Backend: "mystery"},
			wantAllow: false,
		},
		{
			name:      "apple runtime on darwin local stays denied",
			runtime:   "apple",
			brokerOS:  "darwin",
			storage:   localExplicit,
			wantAllow: false,
		},
		{
			name:      "container runtime on darwin local stays denied",
			runtime:   "container",
			brokerOS:  "darwin",
			storage:   localExplicit,
			wantAllow: false,
		},
		{
			name:      "cloudrun on Linux NFSv3 stays denied",
			runtime:   "cloudrun",
			brokerOS:  "linux",
			storage:   nfsV3PVDefault,
			wantAllow: false,
		},
		{
			name:      "unknown runtime on Linux local stays denied",
			runtime:   "custom-rt",
			brokerOS:  "linux",
			storage:   localExplicit,
			wantAllow: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ms := newMemStore()
			tmp := t.TempDir()
			svc, proj, _ := makeTestService(t, ms, tmp, false, nil)
			svc.deps.SupportedRunningRuntimes = SupportedRunningRuntimesForStorage(tc.storage)
			if tc.brokerOS != "" {
				osVal := tc.brokerOS
				svc.deps.BrokerOS = func(string) string { return osVal }
			}
			ms.agents["a-run"] = &store.Agent{
				ID:              "a-run",
				Slug:            "ag-run",
				ProjectID:       proj.ID,
				Phase:           string(state.PhaseRunning),
				Runtime:         tc.runtime,
				RuntimeBrokerID: "broker-1",
			}

			pf, _, err := svc.Preflight(ctx, proj, Request{
				TargetMode:    "clone-per-agent",
				GitRemote:     "https://github.com/org/repo",
				DefaultBranch: "main",
				PreserveAs:    "orig-workspace",
			})
			if err != nil {
				t.Fatalf("Preflight: %v", err)
			}

			if tc.wantAllow {
				if pf.Blocked {
					t.Fatalf("expected allowed (warn only), got blocked with code %q (checks=%+v)", pf.BlockCode, pf.Checks)
				}
				foundWarn := false
				for _, c := range pf.Checks {
					if c.Check == CheckRunningUnsupportedRuntime && c.Status == CheckStatusBlock {
						t.Fatalf("unexpected running_unsupported_runtime block: %+v", c)
					}
					if c.Check == CheckRunningAgents && c.Status == CheckStatusWarn {
						foundWarn = true
					}
				}
				if !foundWarn {
					t.Fatalf("expected running_agents warn check, got %+v", pf.Checks)
				}
			} else {
				if !pf.Blocked || pf.BlockCode != CheckRunningUnsupportedRuntime {
					t.Fatalf("expected block %q, got blocked=%v code=%q (checks=%+v)", CheckRunningUnsupportedRuntime, pf.Blocked, pf.BlockCode, pf.Checks)
				}
			}
		})
	}
}

func TestService_Step1Recheck_RejectsGitRemoteAddedBeforeMove(t *testing.T) {
	ctx := context.Background()
	ms := newMemStore()
	tmp := t.TempDir()
	svc, proj, _ := makeTestService(t, ms, tmp, false, nil)

	// Simulate a project that passed preflight without a GitRemote, then had
	// GitRemote set before execute's Step 1 post-claim recheck runs.
	projSnap := *proj
	ms.projects[proj.ID].GitRemote = "https://github.com/org/existing-git"

	res, err := svc.Start(ctx, &projSnap, "u1", Request{
		TargetMode:    "clone-per-agent",
		GitRemote:     "https://github.com/org/repo",
		DefaultBranch: "main",
		PreserveAs:    "orig-workspace",
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if res.Migration.State != store.WorkspaceMigrationStateFailed {
		t.Fatalf("migration state = %q, want %q", res.Migration.State, store.WorkspaceMigrationStateFailed)
	}
	if res.Migration.ErrorCode != CheckRemoteInvalid {
		t.Fatalf("error code = %q, want %q", res.Migration.ErrorCode, CheckRemoteInvalid)
	}
	// Workspace must NOT have been moved.
	wsDir := filepath.Join(tmp, "projects", proj.ID, "workspace")
	if _, statErr := os.Stat(wsDir); statErr != nil {
		t.Fatalf("workspace directory should remain untouched after Step 1 rejection: %v", statErr)
	}
}

func TestService_Step1Recheck_GitRemoteEdges(t *testing.T) {
	ctx := context.Background()

	t.Run("empty mig.GitRemote with fresh git_remote added is rejected", func(t *testing.T) {
		ms := newMemStore()
		tmp := t.TempDir()
		svc, proj, _ := makeTestService(t, ms, tmp, false, nil)
		ms.projects[proj.ID].GitRemote = "https://github.com/org/added-later.git"

		paths, err := svc.deps.ResolvePaths(ctx, proj, "orig-workspace")
		if err != nil {
			t.Fatalf("ResolvePaths: %v", err)
		}
		mig := &store.ProjectWorkspaceMigration{
			ID:        uuid.New().String(),
			ProjectID: proj.ID,
			FromMode:  string(store.SharingModeSharedPlain),
			ToMode:    string(store.SharingModeClonePerAgent),
			GitRemote: "",
			State:     store.WorkspaceMigrationStateClaimed,
			Step:      store.WorkspaceMigrationStateClaimed,
		}
		if err := ms.CreateProjectWorkspaceMigration(ctx, mig); err != nil {
			t.Fatalf("CreateProjectWorkspaceMigration: %v", err)
		}

		svc.execute(ctx, proj, mig, paths, "")

		got, err := ms.GetProjectWorkspaceMigration(ctx, mig.ID)
		if err != nil {
			t.Fatalf("GetProjectWorkspaceMigration: %v", err)
		}
		if got.State != store.WorkspaceMigrationStateFailed {
			t.Fatalf("migration state = %q, want %q", got.State, store.WorkspaceMigrationStateFailed)
		}
		if got.ErrorCode != CheckRemoteInvalid {
			t.Fatalf("error code = %q, want %q", got.ErrorCode, CheckRemoteInvalid)
		}
		if _, statErr := os.Stat(paths.Source); statErr != nil {
			t.Fatalf("workspace directory should remain untouched after Step 1 rejection: %v", statErr)
		}
	})

	t.Run("equal git_remote with different normalization is allowed", func(t *testing.T) {
		ms := newMemStore()
		tmp := t.TempDir()
		svc, proj, _ := makeTestService(t, ms, tmp, false, nil)

		// Preflight sees canonical HTTPS URL without .git; before Step 1
		// recheck, stored project holds the equivalent SCP/SSH .git form.
		projSnap := *proj
		projSnap.GitRemote = "https://github.com/org/repo"
		projSnap.Labels = map[string]string{
			store.LabelProjectOrigin: store.ProjectOriginHub,
			store.LabelWorkspaceMode: store.WorkspaceModeShared,
		}
		ms.projects[proj.ID].GitRemote = "git@github.com:org/repo.git"
		ms.projects[proj.ID].Labels[store.LabelWorkspaceMode] = store.WorkspaceModeShared

		res, err := svc.Start(ctx, &projSnap, "u1", Request{
			TargetMode:    "clone-per-agent",
			GitRemote:     "https://github.com/org/repo",
			DefaultBranch: "main",
			PreserveAs:    "orig-workspace",
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		if res.Migration.State != store.WorkspaceMigrationStateCompleted {
			t.Fatalf("migration state = %q (errCode=%q err=%q), want %q",
				res.Migration.State, res.Migration.ErrorCode, res.Migration.ErrorDetail, store.WorkspaceMigrationStateCompleted)
		}
	})

	t.Run("git_remote removed between preflight and Step 1 is rejected", func(t *testing.T) {
		ms := newMemStore()
		tmp := t.TempDir()
		svc, proj, _ := makeTestService(t, ms, tmp, false, nil)

		projSnap := *proj
		projSnap.GitRemote = "github.com/org/repo"
		projSnap.Labels = map[string]string{
			store.LabelProjectOrigin: store.ProjectOriginHub,
			store.LabelWorkspaceMode: store.WorkspaceModeShared,
		}
		// Concurrent writer clears git_remote before Step 1 recheck.
		ms.projects[proj.ID].GitRemote = ""
		ms.projects[proj.ID].Labels[store.LabelWorkspaceMode] = store.WorkspaceModeShared

		res, err := svc.Start(ctx, &projSnap, "u1", Request{
			TargetMode:    "clone-per-agent",
			GitRemote:     "https://github.com/org/repo",
			DefaultBranch: "main",
			PreserveAs:    "orig-workspace",
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		if res.Migration.State != store.WorkspaceMigrationStateFailed {
			t.Fatalf("migration state = %q, want %q", res.Migration.State, store.WorkspaceMigrationStateFailed)
		}
		if res.Migration.ErrorCode != CheckRemoteInvalid {
			t.Fatalf("error code = %q, want %q", res.Migration.ErrorCode, CheckRemoteInvalid)
		}
		wsDir := filepath.Join(tmp, "projects", proj.ID, "workspace")
		if _, statErr := os.Stat(wsDir); statErr != nil {
			t.Fatalf("workspace directory should remain untouched after Step 1 rejection: %v", statErr)
		}
	})

	for _, tc := range []struct {
		name        string
		addedRemote string
	}{
		{name: "non-git project with git_remote added equal to mig (https) is rejected", addedRemote: "https://github.com/org/repo"},
		{name: "non-git project with git_remote added equal to mig (scp ssh) is rejected", addedRemote: "git@github.com:org/repo.git"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ms := newMemStore()
			tmp := t.TempDir()
			svc, proj, _ := makeTestService(t, ms, tmp, false, nil)

			// Preflight sees non-git project (GitRemote == ""); before Step 1,
			// stored project has GitRemote set to the same repository as mig.GitRemote.
			projSnap := *proj
			ms.projects[proj.ID].GitRemote = tc.addedRemote
			ms.projects[proj.ID].Labels[store.LabelWorkspaceMode] = store.WorkspaceModeShared

			res, err := svc.Start(ctx, &projSnap, "u1", Request{
				TargetMode:    "clone-per-agent",
				GitRemote:     "https://github.com/org/repo",
				DefaultBranch: "main",
				PreserveAs:    "orig-workspace",
			})
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			if res.Migration.State != store.WorkspaceMigrationStateFailed {
				t.Fatalf("migration state = %q, want %q", res.Migration.State, store.WorkspaceMigrationStateFailed)
			}
			if res.Migration.ErrorCode != CheckRemoteInvalid {
				t.Fatalf("error code = %q, want %q", res.Migration.ErrorCode, CheckRemoteInvalid)
			}
			wsDir := filepath.Join(tmp, "projects", proj.ID, "workspace")
			if _, statErr := os.Stat(wsDir); statErr != nil {
				t.Fatalf("workspace directory should remain untouched after Step 1 rejection: %v", statErr)
			}
		})
	}
}

func TestService_RemoteNormalizationWithCredentialsAndPort(t *testing.T) {
	ctx := context.Background()

	t.Run("preflight blocks https://git@github.com:8443/org/repo against existing github.com/8443/org/repo", func(t *testing.T) {
		ms := newMemStore()
		tmp := t.TempDir()
		svc, proj, _ := makeTestService(t, ms, tmp, false, nil)
		proj.GitRemote = "github.com/8443/org/repo"
		proj.Labels[store.LabelWorkspaceMode] = store.WorkspaceModeShared

		probeCalls := 0
		svc.deps.GitProbe = &countingGitProbe{onProbe: func() { probeCalls++ }}

		dry, err := svc.DryRun(ctx, proj, "u1", Request{
			TargetMode: "clone-per-agent",
			GitRemote:  "https://git@github.com:8443/org/repo",
			DryRun:     true,
		})
		if err != nil {
			t.Fatalf("DryRun: %v", err)
		}
		if probeCalls != 0 {
			t.Fatalf("GitProbe.ProbeRemote called %d time(s), want 0 when remote_invalid blocks", probeCalls)
		}
		foundBlock := false
		for _, c := range dry.Preflight {
			if c.Check == CheckRemoteInvalid && c.Status == CheckStatusBlock {
				foundBlock = true
			}
		}
		if !foundBlock {
			t.Fatalf("expected %q block in preflight, got %+v", CheckRemoteInvalid, dry.Preflight)
		}
	})

	t.Run("Step 1 recheck rejects https://git@github.com:8443/org/repo against snapshot github.com/8443/org/repo", func(t *testing.T) {
		ms := newMemStore()
		tmp := t.TempDir()
		svc, proj, _ := makeTestService(t, ms, tmp, false, nil)

		projSnap := *proj
		projSnap.GitRemote = "github.com/8443/org/repo"
		projSnap.Labels = map[string]string{
			store.LabelProjectOrigin: store.ProjectOriginHub,
			store.LabelWorkspaceMode: store.WorkspaceModeShared,
		}
		ms.projects[proj.ID].GitRemote = "https://git@github.com:8443/org/repo"
		ms.projects[proj.ID].Labels[store.LabelWorkspaceMode] = store.WorkspaceModeShared

		res, err := svc.Start(ctx, &projSnap, "u1", Request{
			TargetMode:    "clone-per-agent",
			GitRemote:     "https://github.com/8443/org/repo",
			DefaultBranch: "main",
			PreserveAs:    "orig-workspace",
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		if res.Migration.State != store.WorkspaceMigrationStateFailed {
			t.Fatalf("migration state = %q, want %q", res.Migration.State, store.WorkspaceMigrationStateFailed)
		}
		if res.Migration.ErrorCode != CheckRemoteInvalid {
			t.Fatalf("error code = %q, want %q", res.Migration.ErrorCode, CheckRemoteInvalid)
		}
		wsDir := filepath.Join(tmp, "projects", proj.ID, "workspace")
		if _, statErr := os.Stat(wsDir); statErr != nil {
			t.Fatalf("workspace directory should remain untouched after Step 1 rejection: %v", statErr)
		}
	})

	t.Run("preflight matches github.com:8443/org/repo with https://git@github.com:8443/org/repo", func(t *testing.T) {
		ms := newMemStore()
		tmp := t.TempDir()
		svc, proj, _ := makeTestService(t, ms, tmp, false, nil)
		// Clear DeriveGitConfig so preflight uses its own normalized remote directly.
		svc.deps.DeriveGitConfig = nil
		proj.GitRemote = "github.com:8443/org/repo"
		proj.Labels[store.LabelWorkspaceMode] = store.WorkspaceModeShared

		pf, _, err := svc.preflight(ctx, proj, "u1", Request{
			TargetMode:    "clone-per-agent",
			GitRemote:     "https://git@github.com:8443/org/repo",
			DefaultBranch: "main",
			PreserveAs:    "orig-workspace",
			Reincarnate:   "none",
		}, true)
		if err != nil {
			t.Fatalf("preflight: %v", err)
		}
		if pf.Blocked {
			t.Fatalf("preflight unexpectedly blocked: code=%q checks=%+v", pf.BlockCode, pf.Checks)
		}
		if pf.ResolvedGitRemote != "github.com:8443/org/repo" {
			t.Fatalf("ResolvedGitRemote = %q, want %q", pf.ResolvedGitRemote, "github.com:8443/org/repo")
		}
	})
}

func TestService_PathScrubbingInPreflightAndFailedStates(t *testing.T) {
	ctx := context.Background()

	t.Run("preflight ResolvePaths error omits host paths", func(t *testing.T) {
		ms := newMemStore()
		tmp := t.TempDir()
		svc, proj, _ := makeTestService(t, ms, tmp, false, nil)
		secretHostPath := "/var/lib/scion/internal-host-root/projects/" + proj.ID + "/workspace"
		svc.deps.ResolvePaths = func(_ context.Context, _ *store.Project, _ string) (Paths, error) {
			return Paths{}, fmt.Errorf("stat %s: permission denied", secretHostPath)
		}

		dry, err := svc.DryRun(ctx, proj, "u1", Request{
			TargetMode: "clone-per-agent",
			GitRemote:  "https://github.com/org/repo",
		})
		if err != nil {
			t.Fatalf("DryRun: %v", err)
		}
		var found *PreflightCheck
		for i := range dry.Preflight {
			if dry.Preflight[i].Check == CheckSourceMissing && dry.Preflight[i].Status == CheckStatusBlock {
				found = &dry.Preflight[i]
				break
			}
		}
		if found == nil {
			t.Fatalf("expected %q block check, got %+v", CheckSourceMissing, dry.Preflight)
		}
		if found.Detail != "cannot resolve workspace paths" {
			t.Fatalf("preflight detail = %q, want %q", found.Detail, "cannot resolve workspace paths")
		}
		if strings.Contains(found.Detail, secretHostPath) || strings.Contains(found.Detail, "/var/lib/scion") {
			t.Fatalf("preflight detail leaked host path: %q", found.Detail)
		}
	})

	t.Run("move_failed before rename omits host paths", func(t *testing.T) {
		ms := newMemStore()
		tmp := t.TempDir()
		fm := &faultMover{
			moveErr: fmt.Errorf("rename %s/projects/src %s/projects/dst: permission denied", tmp, tmp),
		}
		svc, proj, _ := makeTestService(t, ms, tmp, false, fm)

		res, err := svc.Start(ctx, proj, "u1", Request{
			TargetMode: "clone-per-agent",
			GitRemote:  "https://github.com/org/repo",
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		if res.Migration.State != store.WorkspaceMigrationStateFailed || res.Migration.ErrorCode != "move_failed" {
			t.Fatalf("got state=%q code=%q, want failed/move_failed", res.Migration.State, res.Migration.ErrorCode)
		}
		if strings.Contains(res.Migration.ErrorDetail, tmp) || strings.Contains(res.Migration.ErrorDetail, "/") {
			t.Fatalf("move_failed ErrorDetail leaked host path: %q", res.Migration.ErrorDetail)
		}
	})

	t.Run("commit_failed after clean rollback omits host paths", func(t *testing.T) {
		ms := newMemStore()
		tmp := t.TempDir()
		ms.commitErr = fmt.Errorf("pq: disk full at %s/pgdata", tmp)
		svc, proj, _ := makeTestService(t, ms, tmp, false, nil)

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
		if strings.Contains(res.Migration.ErrorDetail, tmp) || strings.Contains(res.Migration.ErrorDetail, "/") {
			t.Fatalf("commit_failed ErrorDetail leaked host path: %q", res.Migration.ErrorDetail)
		}
	})
}

type countingGitProbe struct {
	onProbe func()
}

func (p *countingGitProbe) ProbeRemote(_ context.Context, _ RemoteProbeInput) (RemoteProbeResult, error) {
	if p.onProbe != nil {
		p.onProbe()
	}
	return RemoteProbeResult{Reachable: true, BranchExists: true, ResolvedBranch: "main"}, nil
}

func (p *countingGitProbe) InspectWorkspace(_ context.Context, _ string) (WorkspaceGitStatus, error) {
	return WorkspaceGitStatus{}, nil
}

func TestService_DryRunFlagPropagatedToRemoteProbe(t *testing.T) {
	ctx := context.Background()
	ms := newMemStore()
	tmp := t.TempDir()
	svc, proj, _ := makeTestService(t, ms, tmp, false, nil)

	var seen []bool
	svc.deps.GitProbe = &recordingDryRunProbe{
		onProbe: func(in RemoteProbeInput) {
			seen = append(seen, in.DryRun)
		},
	}

	req := Request{
		TargetMode: "clone-per-agent",
		GitRemote:  "https://github.com/org/repo",
	}
	if _, err := svc.DryRun(ctx, proj, "u1", req); err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if _, err := svc.Start(ctx, proj, "u1", req); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if len(seen) != 2 || !seen[0] || seen[1] {
		t.Fatalf("RemoteProbeInput.DryRun calls = %v, want [true false]", seen)
	}
}

type recordingDryRunProbe struct {
	onProbe func(RemoteProbeInput)
}

func (p *recordingDryRunProbe) ProbeRemote(_ context.Context, in RemoteProbeInput) (RemoteProbeResult, error) {
	if p.onProbe != nil {
		p.onProbe(in)
	}
	return RemoteProbeResult{Reachable: true, BranchExists: true, ResolvedBranch: "main"}, nil
}

func (p *recordingDryRunProbe) InspectWorkspace(_ context.Context, _ string) (WorkspaceGitStatus, error) {
	return WorkspaceGitStatus{}, nil
}
