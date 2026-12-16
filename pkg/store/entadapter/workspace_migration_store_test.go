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

//go:build !no_sqlite

package entadapter_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/projectworkspacemigration"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

func TestProjectWorkspaceMigrationStore_ClaimCommitAndGuards(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)

	proj := &store.Project{
		ID:   uuid.New().String(),
		Name: "Migrate Me",
		Slug: "migrate-me",
		Labels: map[string]string{
			store.LabelProjectOrigin: store.ProjectOriginHub,
			"custom/keep":            "yes",
		},
	}
	if err := cs.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	// Create two agents: one non-deleted (stopped), one soft-deleted.
	ag1 := &store.Agent{
		ID:        uuid.New().String(),
		Slug:      "ag-1",
		Name:      "ag-1",
		ProjectID: proj.ID,
		Phase:     "stopped",
		AppliedConfig: &store.AgentAppliedConfig{
			Workspace: "/mnt/shared/projects/" + proj.ID + "/workspace",
			Branch:    "old-branch",
			Image:     "img:latest",
		},
	}
	if err := cs.CreateAgent(ctx, ag1); err != nil {
		t.Fatalf("CreateAgent ag1: %v", err)
	}

	// Claim migration.
	mig := &store.ProjectWorkspaceMigration{
		ProjectID:     proj.ID,
		FromMode:      string(store.SharingModeSharedPlain),
		ToMode:        string(store.SharingModeClonePerAgent),
		GitRemote:     "https://github.com/org/repo",
		DefaultBranch: "main",
		PreserveAs:    "orig-workspace",
		State:         store.WorkspaceMigrationStateClaimed,
		Step:          store.WorkspaceMigrationStateClaimed,
		InitiatorID:   "user-1",
	}
	if err := cs.CreateProjectWorkspaceMigration(ctx, mig); err != nil {
		t.Fatalf("CreateProjectWorkspaceMigration: %v", err)
	}

	// Second active claim for the same project must fail via partial unique index.
	dup := *mig
	dup.ID = ""
	if err := cs.CreateProjectWorkspaceMigration(ctx, &dup); !errors.Is(err, store.ErrWorkspaceMigrationInProgress) {
		t.Fatalf("duplicate claim err = %v, want ErrWorkspaceMigrationInProgress", err)
	}

	// Guarded writers must fail with ErrWorkspaceMigrationInProgress while claim is held.
	projCopy := *proj
	projCopy.Name = "Renamed During Migration"
	if err := cs.UpdateProject(ctx, &projCopy); !errors.Is(err, store.ErrWorkspaceMigrationInProgress) {
		t.Fatalf("UpdateProject while claimed err = %v, want ErrWorkspaceMigrationInProgress", err)
	}
	if err := cs.DeleteProject(ctx, proj.ID); !errors.Is(err, store.ErrWorkspaceMigrationInProgress) {
		t.Fatalf("DeleteProject while claimed err = %v, want ErrWorkspaceMigrationInProgress", err)
	}
	if _, err := cs.CreateProjectGitSSHKey(ctx, &store.ProjectGitSSHKey{
		ProjectID:   proj.ID,
		PublicKey:   "ssh-ed25519 AAAA",
		Fingerprint: "SHA256:test",
		KeyType:     "ssh-ed25519",
	}); !errors.Is(err, store.ErrWorkspaceMigrationInProgress) {
		t.Fatalf("CreateProjectGitSSHKey while claimed err = %v, want ErrWorkspaceMigrationInProgress", err)
	}

	// Capture a pre-migration agent snapshot to verify state_version bumps
	// on commit and rejects stale writes afterward.
	ag1Before, err := cs.GetAgent(ctx, ag1.ID)
	if err != nil {
		t.Fatalf("GetAgent before commit: %v", err)
	}

	// Move to committing state and commit atomically.
	mig.State = store.WorkspaceMigrationStateCommitting
	mig.Step = store.WorkspaceMigrationStateCommitting
	if err := cs.UpdateProjectWorkspaceMigration(ctx, mig); err != nil {
		t.Fatalf("UpdateProjectWorkspaceMigration: %v", err)
	}

	depth := 1
	now := time.Now().UTC().Truncate(time.Microsecond)
	updatedProj, updatedMig, err := cs.CommitProjectWorkspaceMigration(ctx, store.WorkspaceMigrationCommitInput{
		MigrationID: mig.ID,
		ProjectID:   proj.ID,
		GitRemote:   "https://github.com/org/repo",
		Labels: map[string]string{
			store.LabelWorkspaceMode: store.WorkspaceModePerAgent,
			store.LabelCloneURL:      "https://github.com/org/repo.git",
			store.LabelSourceURL:     "https://github.com/org/repo",
			store.LabelDefaultBranch: "main",
		},
		AppendSharedDir: api.SharedDir{Name: "orig-workspace", ReadOnly: false},
		AgentGitClone: &api.GitCloneConfig{
			URL:    "https://github.com/org/repo.git",
			Branch: "main",
			Depth:  &depth,
		},
		FinalState:  store.WorkspaceMigrationStateCompleted,
		CompletedAt: &now,
	})
	if err != nil {
		t.Fatalf("CommitProjectWorkspaceMigration: %v", err)
	}
	if updatedMig.State != store.WorkspaceMigrationStateCompleted {
		t.Fatalf("migration state = %q, want completed", updatedMig.State)
	}
	if updatedProj.GitRemote != "https://github.com/org/repo" {
		t.Fatalf("project GitRemote = %q", updatedProj.GitRemote)
	}
	if updatedProj.Labels["custom/keep"] != "yes" {
		t.Fatalf("custom label lost: %v", updatedProj.Labels)
	}
	if updatedProj.Labels[store.LabelWorkspaceMode] != store.WorkspaceModePerAgent {
		t.Fatalf("workspace-mode label = %q", updatedProj.Labels[store.LabelWorkspaceMode])
	}
	if len(updatedProj.SharedDirs) != 1 || updatedProj.SharedDirs[0].Name != "orig-workspace" || updatedProj.SharedDirs[0].ReadOnly {
		t.Fatalf("SharedDirs = %+v", updatedProj.SharedDirs)
	}

	// Verify agent applied_config was rewritten while preserving Image.
	gotAg1, err := cs.GetAgent(ctx, ag1.ID)
	if err != nil {
		t.Fatalf("GetAgent: %v", err)
	}
	if gotAg1.AppliedConfig.Workspace != "" || gotAg1.AppliedConfig.Branch != "" {
		t.Fatalf("agent Workspace/Branch not cleared: %+v", gotAg1.AppliedConfig)
	}
	if gotAg1.AppliedConfig.GitClone == nil || gotAg1.AppliedConfig.GitClone.URL != "https://github.com/org/repo.git" {
		t.Fatalf("agent GitClone = %+v", gotAg1.AppliedConfig.GitClone)
	}
	if gotAg1.AppliedConfig.Image != "img:latest" {
		t.Fatalf("agent Image lost: %q", gotAg1.AppliedConfig.Image)
	}
	if gotAg1.StateVersion <= ag1Before.StateVersion {
		t.Fatalf("agent StateVersion = %d, want > %d", gotAg1.StateVersion, ag1Before.StateVersion)
	}

	// A stale agent snapshot loaded BEFORE the migration committed must be
	// rejected with ErrVersionConflict and leave applied_config on GitClone.
	staleAg := *ag1Before
	staleAg.TaskSummary = "stale overwrite"
	if err := cs.UpdateAgent(ctx, &staleAg); !errors.Is(err, store.ErrVersionConflict) {
		t.Fatalf("UpdateAgent with stale pre-migration snapshot err = %v, want ErrVersionConflict", err)
	}
	afterStaleAg, err := cs.GetAgent(ctx, ag1.ID)
	if err != nil {
		t.Fatalf("GetAgent after stale attempt: %v", err)
	}
	if afterStaleAg.AppliedConfig == nil || afterStaleAg.AppliedConfig.Workspace != "" ||
		afterStaleAg.AppliedConfig.GitClone == nil || afterStaleAg.AppliedConfig.GitClone.URL != "https://github.com/org/repo.git" {
		t.Fatalf("stale UpdateAgent corrupted migrated applied_config: %+v", afterStaleAg.AppliedConfig)
	}

	// A stale project snapshot loaded BEFORE the migration committed must be
	// rejected with ErrVersionConflict and leave git_remote, labels, and
	// SharedDirs untouched.
	staleProj := *proj
	staleProj.Name = "Stale Overwrite Attempt"
	if err := cs.UpdateProject(ctx, &staleProj); !errors.Is(err, store.ErrVersionConflict) {
		t.Fatalf("UpdateProject with stale pre-migration snapshot err = %v, want ErrVersionConflict", err)
	}
	afterStale, err := cs.GetProject(ctx, proj.ID)
	if err != nil {
		t.Fatalf("GetProject after stale attempt: %v", err)
	}
	if afterStale.GitRemote != "https://github.com/org/repo" ||
		afterStale.Labels[store.LabelWorkspaceMode] != store.WorkspaceModePerAgent ||
		len(afterStale.SharedDirs) != 1 || afterStale.SharedDirs[0].Name != "orig-workspace" {
		t.Fatalf("stale UpdateProject corrupted migrated project: %+v", afterStale)
	}

	// Claim is released: GetActiveProjectWorkspaceMigration returns ErrNotFound and
	// UpdateProject with the fresh post-migration snapshot succeeds.
	if _, err := cs.GetActiveProjectWorkspaceMigration(ctx, proj.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("GetActive after commit err = %v, want ErrNotFound", err)
	}
	latest, err := cs.GetLatestProjectWorkspaceMigration(ctx, proj.ID)
	if err != nil || latest.ID != mig.ID {
		t.Fatalf("GetLatest = (%+v, %v), want %s", latest, err, mig.ID)
	}
	updatedProj.Name = "Renamed After Migration"
	if err := cs.UpdateProject(ctx, updatedProj); err != nil {
		t.Fatalf("UpdateProject after commit: %v", err)
	}
}

func TestCommitProjectWorkspaceMigration_CorruptAppliedConfigFailsClosed(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)

	proj := &store.Project{
		ID:   uuid.New().String(),
		Name: "Corrupt Agent Project",
		Slug: "corrupt-agent-project",
		Labels: map[string]string{
			store.LabelProjectOrigin: store.ProjectOriginHub,
		},
	}
	if err := cs.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	ag := &store.Agent{
		ID:        uuid.New().String(),
		Slug:      "ag-corrupt",
		Name:      "ag-corrupt",
		ProjectID: proj.ID,
		Phase:     "stopped",
		AppliedConfig: &store.AgentAppliedConfig{
			Image:     "scion-agent:test",
			Workspace: "/mnt/shared/workspace",
		},
	}
	if err := cs.CreateAgent(ctx, ag); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}

	// Corrupt the stored applied_config JSON directly in the database.
	if err := client.Agent.UpdateOneID(uuid.MustParse(ag.ID)).
		SetAppliedConfig("{corrupt-json").
		Exec(ctx); err != nil {
		t.Fatalf("corrupt applied_config: %v", err)
	}

	mig := &store.ProjectWorkspaceMigration{
		ProjectID:     proj.ID,
		FromMode:      string(store.SharingModeSharedPlain),
		ToMode:        string(store.SharingModeClonePerAgent),
		GitRemote:     "https://github.com/org/repo",
		DefaultBranch: "main",
		PreserveAs:    "orig-workspace",
		State:         store.WorkspaceMigrationStateCommitting,
		Step:          store.WorkspaceMigrationStateCommitting,
	}
	if err := cs.CreateProjectWorkspaceMigration(ctx, mig); err != nil {
		t.Fatalf("CreateProjectWorkspaceMigration: %v", err)
	}

	depth := 1
	now := time.Now().UTC()
	_, _, err := cs.CommitProjectWorkspaceMigration(ctx, store.WorkspaceMigrationCommitInput{
		MigrationID: mig.ID,
		ProjectID:   proj.ID,
		GitRemote:   "https://github.com/org/repo",
		Labels: map[string]string{
			store.LabelWorkspaceMode: store.WorkspaceModePerAgent,
			store.LabelCloneURL:      "https://github.com/org/repo.git",
			store.LabelDefaultBranch: "main",
		},
		AppendSharedDir: api.SharedDir{Name: "orig-workspace"},
		AgentGitClone:   &api.GitCloneConfig{URL: "https://github.com/org/repo.git", Branch: "main", Depth: &depth},
		FinalState:      store.WorkspaceMigrationStateCompleted,
		CompletedAt:     &now,
	})
	if err == nil {
		t.Fatal("CommitProjectWorkspaceMigration succeeded with corrupt applied_config, want error")
	}

	// Transaction must have rolled back: project is still non-git shared-plain
	// and the migration claim is still held for the rollback path.
	afterProj, err := cs.GetProject(ctx, proj.ID)
	if err != nil {
		t.Fatalf("GetProject after failed commit: %v", err)
	}
	if afterProj.GitRemote != "" || afterProj.SharingMode() != store.SharingModeSharedPlain {
		t.Fatalf("project was modified despite failed commit: git_remote=%q mode=%q", afterProj.GitRemote, afterProj.SharingMode())
	}
	if _, err := cs.GetActiveProjectWorkspaceMigration(ctx, proj.ID); err != nil {
		t.Fatalf("migration claim should remain active for rollback after failed commit, got err=%v", err)
	}
}
func TestProjectWorkspaceMigrationStore_LeaseAndReconcilerOps(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)

	proj := &store.Project{
		ID:   uuid.New().String(),
		Name: "Lease Test Project",
		Slug: "lease-test-proj",
	}
	if err := cs.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	// No active migrations initially.
	hasActive, err := cs.HasActiveProjectWorkspaceMigrations(ctx)
	if err != nil {
		t.Fatalf("HasActiveProjectWorkspaceMigrations: %v", err)
	}
	if hasActive {
		t.Fatal("expected hasActive=false initially")
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	liveExp := now.Add(30 * time.Second)
	mig := &store.ProjectWorkspaceMigration{
		ProjectID:      proj.ID,
		FromMode:       string(store.SharingModeSharedPlain),
		ToMode:         string(store.SharingModeClonePerAgent),
		GitRemote:      "https://github.com/org/repo",
		DefaultBranch:  "main",
		PreserveAs:     "orig-workspace",
		State:          store.WorkspaceMigrationStateMoving,
		Step:           store.WorkspaceMigrationStateMoving,
		LeaseOwner:     "replica-a",
		LeaseExpiresAt: &liveExp,
	}
	if err := cs.CreateProjectWorkspaceMigration(ctx, mig); err != nil {
		t.Fatalf("CreateProjectWorkspaceMigration: %v", err)
	}

	hasActive, err = cs.HasActiveProjectWorkspaceMigrations(ctx)
	if err != nil || !hasActive {
		t.Fatalf("HasActiveProjectWorkspaceMigrations = (%v, %v), want (true, nil)", hasActive, err)
	}

	// Live lease: not listed as expired and cannot be acquired by replica-b.
	expired, err := cs.ListExpiredProjectWorkspaceMigrations(ctx, now, 0)
	if err != nil {
		t.Fatalf("ListExpiredProjectWorkspaceMigrations: %v", err)
	}
	if len(expired) != 0 {
		t.Fatalf("expected 0 expired rows while lease is live, got %d", len(expired))
	}
	if _, ok, err := cs.AcquireProjectWorkspaceMigrationLease(ctx, mig.ID, "replica-b", now, now.Add(30*time.Second)); err != nil || ok {
		t.Fatalf("Acquire with live lease = (%v, %v), want (false, nil)", ok, err)
	}

	// Empty leaseOwner is rejected with ErrInvalidInput on Acquire and Renew.
	if _, _, err := cs.AcquireProjectWorkspaceMigrationLease(ctx, mig.ID, "", now, now.Add(30*time.Second)); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("Acquire with empty leaseOwner err = %v, want ErrInvalidInput", err)
	}
	if _, err := cs.RenewProjectWorkspaceMigrationLease(ctx, mig.ID, "", now.Add(30*time.Second)); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("Renew with empty leaseOwner err = %v, want ErrInvalidInput", err)
	}

	// Renew succeeds for current owner, fails for other owner.
	renewedExp := now.Add(60 * time.Second)
	if ok, err := cs.RenewProjectWorkspaceMigrationLease(ctx, mig.ID, "replica-b", renewedExp); err != nil || ok {
		t.Fatalf("Renew by wrong owner = (%v, %v), want (false, nil)", ok, err)
	}
	if ok, err := cs.RenewProjectWorkspaceMigrationLease(ctx, mig.ID, "replica-a", renewedExp); err != nil || !ok {
		t.Fatalf("Renew by current owner = (%v, %v), want (true, nil)", ok, err)
	}

	// UpdateOwnedProjectWorkspaceMigration fences on lease_owner and preserves
	// the renewed LeaseExpiresAt in the DB when ClearLease is false.
	if ok, err := cs.UpdateOwnedProjectWorkspaceMigration(ctx, mig.ID, "replica-b", store.WorkspaceMigrationStateUpdate{
		State: store.WorkspaceMigrationStateCommitting,
		Step:  store.WorkspaceMigrationStateCommitting,
	}); err != nil || ok {
		t.Fatalf("UpdateOwned by wrong owner = (%v, %v), want (false, nil)", ok, err)
	}
	if ok, err := cs.UpdateOwnedProjectWorkspaceMigration(ctx, mig.ID, "replica-a", store.WorkspaceMigrationStateUpdate{
		State: store.WorkspaceMigrationStateCommitting,
		Step:  store.WorkspaceMigrationStateCommitting,
	}); err != nil || !ok {
		t.Fatalf("UpdateOwned by current owner = (%v, %v), want (true, nil)", ok, err)
	}
	afterOwned, err := cs.GetProjectWorkspaceMigration(ctx, mig.ID)
	if err != nil {
		t.Fatalf("GetProjectWorkspaceMigration after UpdateOwned: %v", err)
	}
	if afterOwned.State != store.WorkspaceMigrationStateCommitting {
		t.Fatalf("state = %q, want committing", afterOwned.State)
	}
	if afterOwned.LeaseExpiresAt == nil || !afterOwned.LeaseExpiresAt.Equal(renewedExp) {
		t.Fatalf("UpdateOwned rewound LeaseExpiresAt: got %v, want %v", afterOwned.LeaseExpiresAt, renewedExp)
	}

	// After lease expires, replica-b sees it and atomically acquires it.
	afterExp := renewedExp.Add(time.Second)
	expired, err = cs.ListExpiredProjectWorkspaceMigrations(ctx, afterExp, 0)
	if err != nil || len(expired) != 1 || expired[0].ID != mig.ID {
		t.Fatalf("ListExpired after expiry = (%d, %v), want 1", len(expired), err)
	}
	newExp := afterExp.Add(30 * time.Second)
	acquired, ok, err := cs.AcquireProjectWorkspaceMigrationLease(ctx, mig.ID, "replica-b", afterExp, newExp)
	if err != nil || !ok || acquired == nil {
		t.Fatalf("Acquire after expiry = (%v, %v, %v), want ok", acquired, ok, err)
	}
	if acquired.LeaseOwner != "replica-b" {
		t.Fatalf("LeaseOwner = %q, want replica-b", acquired.LeaseOwner)
	}
	// A concurrent replica-c loses the CAS race.
	if _, ok, err := cs.AcquireProjectWorkspaceMigrationLease(ctx, mig.ID, "replica-c", afterExp, newExp); err != nil || ok {
		t.Fatalf("second Acquire = (%v, %v), want (false, nil)", ok, err)
	}

	// Commit with wrong LeaseOwner is rejected by fencing.
	acquired.State = store.WorkspaceMigrationStateCommitting
	acquired.Step = store.WorkspaceMigrationStateCommitting
	if err := cs.UpdateProjectWorkspaceMigration(ctx, acquired); err != nil {
		t.Fatalf("UpdateProjectWorkspaceMigration(committing): %v", err)
	}
	if _, _, err := cs.CommitProjectWorkspaceMigration(ctx, store.WorkspaceMigrationCommitInput{
		MigrationID: mig.ID,
		ProjectID:   proj.ID,
		GitRemote:   "https://github.com/org/repo",
		Labels:      map[string]string{store.LabelWorkspaceMode: store.WorkspaceModePerAgent},
		LeaseOwner:  "replica-a",
	}); !errors.Is(err, store.ErrVersionConflict) {
		t.Fatalf("Commit with stale LeaseOwner err = %v, want ErrVersionConflict", err)
	}

	// Transition to needs_attention: excluded from HasActive and ListExpired.
	acquired.State = store.WorkspaceMigrationStateNeedsAttention
	acquired.Step = store.WorkspaceMigrationStateNeedsAttention
	acquired.LeaseOwner = ""
	acquired.LeaseExpiresAt = nil
	if err := cs.UpdateProjectWorkspaceMigration(ctx, acquired); err != nil {
		t.Fatalf("UpdateProjectWorkspaceMigration(needs_attention): %v", err)
	}
	hasActive, err = cs.HasActiveProjectWorkspaceMigrations(ctx)
	if err != nil || hasActive {
		t.Fatalf("HasActive in needs_attention = (%v, %v), want (false, nil)", hasActive, err)
	}

	// TransitionNeedsAttentionWorkspaceMigration atomically moves needs_attention -> failed.
	doneAt := afterExp.Add(5 * time.Second)
	abandoned, ok, err := cs.TransitionNeedsAttentionWorkspaceMigration(
		ctx, mig.ID, store.WorkspaceMigrationStateFailed, "", nil, &doneAt, "abandoned_by_admin", "resolved",
	)
	if err != nil || !ok || abandoned == nil {
		t.Fatalf("TransitionNeedsAttention = (%v, %v, %v), want ok", abandoned, ok, err)
	}
	if abandoned.State != store.WorkspaceMigrationStateFailed || abandoned.CompletedAt == nil {
		t.Fatalf("unexpected abandoned row: %+v", abandoned)
	}
	// Second transition fails CAS (no longer in needs_attention).
	if _, ok, err := cs.TransitionNeedsAttentionWorkspaceMigration(
		ctx, mig.ID, store.WorkspaceMigrationStateRollingBack, "replica-b", &newExp, nil, "", "",
	); err != nil || ok {
		t.Fatalf("second TransitionNeedsAttention = (%v, %v), want (false, nil)", ok, err)
	}
}

func TestProjectWorkspaceMigrationStore_StartReincarnationCASAndRecovery(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)

	proj := &store.Project{
		ID:   uuid.New().String(),
		Name: "CAS Reincarnate Project",
		Slug: "cas-reinc-proj",
	}
	if err := cs.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	mig := &store.ProjectWorkspaceMigration{
		ProjectID:        proj.ID,
		FromMode:         string(store.SharingModeSharedPlain),
		ToMode:           string(store.SharingModeClonePerAgent),
		GitRemote:        "https://github.com/org/repo",
		DefaultBranch:    "main",
		PreserveAs:       "orig-workspace",
		State:            store.WorkspaceMigrationStateCompleted,
		Step:             store.WorkspaceMigrationStateCompleted,
		ReincarnateScope: "none",
		CompletedAt:      &now,
	}
	if err := cs.CreateProjectWorkspaceMigration(ctx, mig); err != nil {
		t.Fatalf("CreateProjectWorkspaceMigration: %v", err)
	}

	// Wrong project returns ErrNotFound.
	leaseExp := time.Now().UTC().Add(30 * time.Second)
	if _, err := cs.StartProjectWorkspaceMigrationReincarnation(ctx, uuid.New().String(), mig.ID, "running", now, now.Add(-time.Hour), "replica-a:1", leaseExp); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("wrong project err = %v, want ErrNotFound", err)
	}

	// 5 concurrent CAS attempts: exactly 1 must win and 4 must get ErrVersionConflict.
	const callers = 5
	var wins, conflicts atomic.Int32
	var winnerOwner string
	var winMu sync.Mutex
	startCh := make(chan struct{})
	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startCh
			owner := fmt.Sprintf("replica-a:%d", idx)
			callNow := time.Now().UTC()
			res, err := cs.StartProjectWorkspaceMigrationReincarnation(ctx, proj.ID, mig.ID, "running", callNow, callNow.Add(-11*time.Minute), owner, callNow.Add(30*time.Second))
			if err == nil {
				wins.Add(1)
				winMu.Lock()
				winnerOwner = res.LeaseOwner
				winMu.Unlock()
			} else if errors.Is(err, store.ErrVersionConflict) {
				conflicts.Add(1)
			} else {
				t.Errorf("unexpected CAS error: %v", err)
			}
		}(i)
	}
	close(startCh)
	wg.Wait()

	if wins.Load() != 1 || conflicts.Load() != callers-1 {
		t.Fatalf("concurrent CAS: wins=%d conflicts=%d, want 1 and %d", wins.Load(), conflicts.Load(), callers-1)
	}

	// Fresh reincarnating row with live lease must reject takeover with ErrVersionConflict.
	checkNow := time.Now().UTC()
	if _, err := cs.StartProjectWorkspaceMigrationReincarnation(ctx, proj.ID, mig.ID, "all", checkNow, checkNow.Add(-11*time.Minute), "replica-b:1", checkNow.Add(30*time.Second)); !errors.Is(err, store.ErrVersionConflict) {
		t.Fatalf("fresh reincarnating takeover err = %v, want ErrVersionConflict", err)
	}

	// UpdateOwnedProjectWorkspaceMigration fences reincarnations writes on lease_owner.
	recs := []store.WorkspaceMigrationReincarnation{{AgentID: "ag-1", ReincarnationID: "r-1", Outcome: store.WorkspaceMigrationReincarnationOutcomeCompleted}}
	if ok, err := cs.UpdateOwnedProjectWorkspaceMigration(ctx, mig.ID, "wrong-owner", store.WorkspaceMigrationStateUpdate{
		State: store.WorkspaceMigrationStateReincarnating, Step: store.WorkspaceMigrationStateReincarnating,
		CompletedAt: &now, SetReincarnations: true, Reincarnations: recs,
	}); err != nil || ok {
		t.Fatalf("UpdateOwned with wrong owner = (%v, %v), want (false, nil)", ok, err)
	}
	if ok, err := cs.UpdateOwnedProjectWorkspaceMigration(ctx, mig.ID, winnerOwner, store.WorkspaceMigrationStateUpdate{
		State: store.WorkspaceMigrationStateReincarnating, Step: store.WorkspaceMigrationStateReincarnating,
		CompletedAt: &now, SetReincarnations: true, Reincarnations: recs,
	}); err != nil || !ok {
		t.Fatalf("UpdateOwned with winner owner = (%v, %v), want (true, nil)", ok, err)
	}

	// Expire the lease directly to simulate a crashed worker; takeover must succeed.
	migUID := uuid.MustParse(mig.ID)
	expiredAt := time.Now().UTC().Add(-time.Second).Truncate(time.Microsecond)
	if _, err := client.ProjectWorkspaceMigration.Update().
		Where(projectworkspacemigration.IDEQ(migUID)).
		SetLeaseExpiresAt(expiredAt).
		Save(ctx); err != nil {
		t.Fatalf("expire lease_expires_at: %v", err)
	}
	recNow := time.Now().UTC()
	recovered, err := cs.StartProjectWorkspaceMigrationReincarnation(ctx, proj.ID, mig.ID, "all", recNow, recNow.Add(-11*time.Minute), "replica-b:2", recNow.Add(30*time.Second))
	if err != nil {
		t.Fatalf("expired-lease reincarnating takeover err = %v, want nil", err)
	}
	if recovered.State != store.WorkspaceMigrationStateReincarnating || recovered.ReincarnateScope != "all" || recovered.LeaseOwner != "replica-b:2" {
		t.Fatalf("recovered = %+v, want reincarnating/all/replica-b:2", recovered)
	}

	// Nil-lease abandoned row with backdated updated_at must also be taken over cleanly.
	abandonedAt := time.Now().UTC().Add(-20 * time.Minute).Truncate(time.Microsecond)
	if _, err := client.ProjectWorkspaceMigration.Update().
		Where(projectworkspacemigration.IDEQ(migUID)).
		ClearLeaseExpiresAt().
		SetUpdatedAt(abandonedAt).
		Save(ctx); err != nil {
		t.Fatalf("backdate updated_at: %v", err)
	}
	nilNow := time.Now().UTC()
	recoveredNilLease, err := cs.StartProjectWorkspaceMigrationReincarnation(ctx, proj.ID, mig.ID, "running", nilNow, nilNow.Add(-11*time.Minute), "replica-c:3", nilNow.Add(30*time.Second))
	if err != nil {
		t.Fatalf("nil-lease abandoned takeover err = %v, want nil", err)
	}
	if recoveredNilLease.LeaseOwner != "replica-c:3" || !recoveredNilLease.UpdatedAt.After(abandonedAt) {
		t.Fatalf("recoveredNilLease = %+v, want replica-c:3 with refreshed UpdatedAt", recoveredNilLease)
	}
}

func TestProjectWorkspaceMigrationStore_ReincarnatingLeaseRenewalAndValidation(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)

	proj := &store.Project{
		ID:        uuid.New().String(),
		Name:      "reincarnate-renew-proj",
		Slug:      "reincarnate-renew-proj",
		GitRemote: "https://github.com/org/reincarnate-renew",
	}
	if err := cs.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	mig := &store.ProjectWorkspaceMigration{
		ID:               uuid.New().String(),
		ProjectID:        proj.ID,
		FromMode:         string(store.SharingModeSharedPlain),
		ToMode:           string(store.SharingModeClonePerAgent),
		GitRemote:        proj.GitRemote,
		DefaultBranch:    "main",
		PreserveAs:       "shared-workspace-pre-migration",
		State:            store.WorkspaceMigrationStateCompleted,
		Step:             store.WorkspaceMigrationStateCompleted,
		ReincarnateScope: "none",
		CompletedAt:      &now,
	}
	if err := cs.CreateProjectWorkspaceMigration(ctx, mig); err != nil {
		t.Fatalf("CreateProjectWorkspaceMigration: %v", err)
	}

	t.Run("empty leaseOwner rejected with ErrInvalidInput", func(t *testing.T) {
		if _, err := cs.StartProjectWorkspaceMigrationReincarnation(ctx, proj.ID, mig.ID, "running", now, now.Add(-11*time.Minute), "", now.Add(30*time.Second)); !errors.Is(err, store.ErrInvalidInput) {
			t.Fatalf("empty leaseOwner err = %v, want ErrInvalidInput", err)
		}
	})

	t.Run("reincarnating lease renewal and reconciler exclusion", func(t *testing.T) {
		mig2 := &store.ProjectWorkspaceMigration{
			ID:               uuid.New().String(),
			ProjectID:        proj.ID,
			FromMode:         string(store.SharingModeSharedPlain),
			ToMode:           string(store.SharingModeClonePerAgent),
			GitRemote:        proj.GitRemote,
			DefaultBranch:    "main",
			PreserveAs:       "shared-workspace-pre-migration",
			State:            store.WorkspaceMigrationStateCompleted,
			Step:             store.WorkspaceMigrationStateCompleted,
			ReincarnateScope: "none",
			CompletedAt:      &now,
		}
		if err := cs.CreateProjectWorkspaceMigration(ctx, mig2); err != nil {
			t.Fatalf("CreateProjectWorkspaceMigration: %v", err)
		}

		// Transition into reincarnating with an active lease.
		initialExp := now.Add(30 * time.Second)
		started, err := cs.StartProjectWorkspaceMigrationReincarnation(ctx, proj.ID, mig2.ID, "running", now, now.Add(-11*time.Minute), "worker-1", initialExp)
		if err != nil {
			t.Fatalf("StartProjectWorkspaceMigrationReincarnation: %v", err)
		}
		if started.State != store.WorkspaceMigrationStateReincarnating {
			t.Fatalf("state = %q, want reincarnating", started.State)
		}

		// Renew with matching owner on a reincarnating row must succeed and advance lease_expires_at.
		extendedExp := initialExp.Add(45 * time.Second)
		ok, err := cs.RenewProjectWorkspaceMigrationLease(ctx, mig2.ID, "worker-1", extendedExp)
		if err != nil || !ok {
			t.Fatalf("RenewProjectWorkspaceMigrationLease(matching owner) = (%v, %v), want (true, nil)", ok, err)
		}
		got, err := cs.GetProjectWorkspaceMigration(ctx, mig2.ID)
		if err != nil {
			t.Fatalf("GetProjectWorkspaceMigration: %v", err)
		}
		if got.LeaseExpiresAt == nil || !got.LeaseExpiresAt.Equal(extendedExp) {
			t.Fatalf("LeaseExpiresAt = %v, want %v", got.LeaseExpiresAt, extendedExp)
		}

		// Renew with mismatched owner must return false and leave lease_expires_at unchanged.
		ok, err = cs.RenewProjectWorkspaceMigrationLease(ctx, mig2.ID, "worker-other", extendedExp.Add(time.Minute))
		if err != nil || ok {
			t.Fatalf("RenewProjectWorkspaceMigrationLease(wrong owner) = (%v, %v), want (false, nil)", ok, err)
		}
		gotAfterMismatch, err := cs.GetProjectWorkspaceMigration(ctx, mig2.ID)
		if err != nil {
			t.Fatalf("GetProjectWorkspaceMigration: %v", err)
		}
		if gotAfterMismatch.LeaseExpiresAt == nil || !gotAfterMismatch.LeaseExpiresAt.Equal(extendedExp) {
			t.Fatalf("LeaseExpiresAt after mismatch = %v, want %v", gotAfterMismatch.LeaseExpiresAt, extendedExp)
		}

		// Expire the reincarnating row's lease: ListExpired and Acquire must still ignore it.
		migUID := uuid.MustParse(mig2.ID)
		expiredAt := now.Add(-5 * time.Minute)
		if _, err := client.ProjectWorkspaceMigration.Update().
			Where(projectworkspacemigration.IDEQ(migUID)).
			SetLeaseExpiresAt(expiredAt).
			Save(ctx); err != nil {
			t.Fatalf("expire reincarnating lease: %v", err)
		}

		expired, err := cs.ListExpiredProjectWorkspaceMigrations(ctx, now, 0)
		if err != nil {
			t.Fatalf("ListExpiredProjectWorkspaceMigrations: %v", err)
		}
		for _, row := range expired {
			if row.ID == mig2.ID {
				t.Fatalf("ListExpiredProjectWorkspaceMigrations unexpectedly returned reincarnating row %s", mig2.ID)
			}
		}

		if acqRow, acqOK, err := cs.AcquireProjectWorkspaceMigrationLease(ctx, mig2.ID, "reconciler-1", now, now.Add(time.Minute)); err != nil || acqOK || acqRow != nil {
			t.Fatalf("AcquireProjectWorkspaceMigrationLease on reincarnating row = (%+v, %v, %v), want (nil, false, nil)", acqRow, acqOK, err)
		}
	})
}

func TestProjectWorkspaceMigrationStore_PostUpdateLeaseOwnerVerification(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)

	// Install a one-shot query interceptor that simulates another replica
	// taking over lease_owner between the conditional UPDATE and the
	// post-update Get.
	var hijackTarget atomic.Value // stores uuid.UUID (uuid.Nil when disabled)
	hijackTarget.Store(uuid.Nil)
	var hijackArmed atomic.Bool

	client.ProjectWorkspaceMigration.Intercept(ent.InterceptFunc(func(next ent.Querier) ent.Querier {
		return ent.QuerierFunc(func(qCtx context.Context, q ent.Query) (ent.Value, error) {
			if hijackArmed.CompareAndSwap(true, false) {
				if uid, ok := hijackTarget.Load().(uuid.UUID); ok && uid != uuid.Nil {
					if _, uErr := client.ProjectWorkspaceMigration.Update().
						Where(projectworkspacemigration.IDEQ(uid)).
						SetLeaseOwner("concurrent-winner").
						Save(qCtx); uErr != nil {
						return nil, uErr
					}
				}
			}
			return next.Query(qCtx, q)
		})
	}))

	now := time.Now().UTC().Truncate(time.Microsecond)
	expiredAt := now.Add(-time.Minute)
	newExp := now.Add(30 * time.Second)

	t.Run("AcquireProjectWorkspaceMigrationLease returns false on LeaseOwner mismatch", func(t *testing.T) {
		proj := &store.Project{ID: uuid.New().String(), Name: "Hijack Acquire", Slug: "hijack-acquire"}
		if err := cs.CreateProject(ctx, proj); err != nil {
			t.Fatalf("CreateProject: %v", err)
		}
		mig := &store.ProjectWorkspaceMigration{
			ProjectID:      proj.ID,
			FromMode:       string(store.SharingModeSharedPlain),
			ToMode:         string(store.SharingModeClonePerAgent),
			GitRemote:      "https://github.com/org/repo",
			DefaultBranch:  "main",
			PreserveAs:     "orig-workspace",
			State:          store.WorkspaceMigrationStateMoving,
			Step:           store.WorkspaceMigrationStateMoving,
			LeaseOwner:     "stale-owner",
			LeaseExpiresAt: &expiredAt,
		}
		if err := cs.CreateProjectWorkspaceMigration(ctx, mig); err != nil {
			t.Fatalf("CreateProjectWorkspaceMigration: %v", err)
		}

		hijackTarget.Store(uuid.MustParse(mig.ID))
		hijackArmed.Store(true)
		row, ok, err := cs.AcquireProjectWorkspaceMigrationLease(ctx, mig.ID, "replica-a", now, newExp)
		if err != nil || ok || row != nil {
			t.Fatalf("AcquireProjectWorkspaceMigrationLease = (%+v, %v, %v), want (nil, false, nil)", row, ok, err)
		}
		if hijackArmed.Load() {
			t.Fatal("expected post-update Get interceptor to fire")
		}
	})

	t.Run("TransitionNeedsAttentionWorkspaceMigration returns false on LeaseOwner mismatch", func(t *testing.T) {
		proj := &store.Project{ID: uuid.New().String(), Name: "Hijack Resolve", Slug: "hijack-resolve"}
		if err := cs.CreateProject(ctx, proj); err != nil {
			t.Fatalf("CreateProject: %v", err)
		}
		mig := &store.ProjectWorkspaceMigration{
			ProjectID:     proj.ID,
			FromMode:      string(store.SharingModeSharedPlain),
			ToMode:        string(store.SharingModeClonePerAgent),
			GitRemote:     "https://github.com/org/repo",
			DefaultBranch: "main",
			PreserveAs:    "orig-workspace",
			State:         store.WorkspaceMigrationStateNeedsAttention,
			Step:          store.WorkspaceMigrationStateNeedsAttention,
		}
		if err := cs.CreateProjectWorkspaceMigration(ctx, mig); err != nil {
			t.Fatalf("CreateProjectWorkspaceMigration: %v", err)
		}

		hijackTarget.Store(uuid.MustParse(mig.ID))
		hijackArmed.Store(true)
		row, ok, err := cs.TransitionNeedsAttentionWorkspaceMigration(
			ctx, mig.ID, store.WorkspaceMigrationStateRollingBack, "replica-a", &newExp, nil, "rollback_failed", "retry",
		)
		if err != nil || ok || row != nil {
			t.Fatalf("TransitionNeedsAttentionWorkspaceMigration = (%+v, %v, %v), want (nil, false, nil)", row, ok, err)
		}
		if hijackArmed.Load() {
			t.Fatal("expected post-update Get interceptor to fire")
		}
	})

	t.Run("StartProjectWorkspaceMigrationReincarnation returns ErrVersionConflict on LeaseOwner mismatch", func(t *testing.T) {
		proj := &store.Project{ID: uuid.New().String(), Name: "Hijack Reincarnate", Slug: "hijack-reincarnate"}
		if err := cs.CreateProject(ctx, proj); err != nil {
			t.Fatalf("CreateProject: %v", err)
		}
		doneAt := now.Add(-2 * time.Minute)
		mig := &store.ProjectWorkspaceMigration{
			ProjectID:     proj.ID,
			FromMode:      string(store.SharingModeSharedPlain),
			ToMode:        string(store.SharingModeClonePerAgent),
			GitRemote:     "https://github.com/org/repo",
			DefaultBranch: "main",
			PreserveAs:    "orig-workspace",
			State:         store.WorkspaceMigrationStateCompleted,
			Step:          store.WorkspaceMigrationStateCompleted,
			CompletedAt:   &doneAt,
		}
		if err := cs.CreateProjectWorkspaceMigration(ctx, mig); err != nil {
			t.Fatalf("CreateProjectWorkspaceMigration: %v", err)
		}

		hijackTarget.Store(uuid.MustParse(mig.ID))
		hijackArmed.Store(true)
		row, err := cs.StartProjectWorkspaceMigrationReincarnation(
			ctx, proj.ID, mig.ID, "running", now, now.Add(-11*time.Minute), "replica-a", newExp,
		)
		if !errors.Is(err, store.ErrVersionConflict) || row != nil {
			t.Fatalf("StartProjectWorkspaceMigrationReincarnation = (%+v, %v), want (nil, ErrVersionConflict)", row, err)
		}
		if hijackArmed.Load() {
			t.Fatal("expected post-update Get interceptor to fire")
		}
	})
}

func TestProjectWorkspaceMigrationStore_ListExpiredLimit(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)

	now := time.Now().UTC().Truncate(time.Microsecond)
	expiredAt := now.Add(-time.Minute)
	createdIDs := make([]string, 0, 5)

	for i := range 5 {
		proj := &store.Project{
			ID:   uuid.New().String(),
			Name: fmt.Sprintf("Limit Project %d", i),
			Slug: fmt.Sprintf("limit-proj-%d", i),
		}
		if err := cs.CreateProject(ctx, proj); err != nil {
			t.Fatalf("CreateProject %d: %v", i, err)
		}
		mig := &store.ProjectWorkspaceMigration{
			ProjectID:      proj.ID,
			FromMode:       string(store.SharingModeSharedPlain),
			ToMode:         string(store.SharingModeClonePerAgent),
			GitRemote:      "https://github.com/org/repo",
			DefaultBranch:  "main",
			PreserveAs:     "orig-workspace",
			State:          store.WorkspaceMigrationStateMoving,
			Step:           store.WorkspaceMigrationStateMoving,
			LeaseOwner:     "crashed-hub",
			LeaseExpiresAt: &expiredAt,
			CreatedAt:      now.Add(time.Duration(i-10) * time.Minute),
			UpdatedAt:      now.Add(time.Duration(i-10) * time.Minute),
		}
		if err := cs.CreateProjectWorkspaceMigration(ctx, mig); err != nil {
			t.Fatalf("CreateProjectWorkspaceMigration %d: %v", i, err)
		}
		createdIDs = append(createdIDs, mig.ID)
	}

	gotLimited, err := cs.ListExpiredProjectWorkspaceMigrations(ctx, now, 2)
	if err != nil {
		t.Fatalf("ListExpiredProjectWorkspaceMigrations(limit=2): %v", err)
	}
	if len(gotLimited) != 2 {
		t.Fatalf("len(gotLimited) = %d, want 2", len(gotLimited))
	}
	if gotLimited[0].ID != createdIDs[0] || gotLimited[1].ID != createdIDs[1] {
		t.Fatalf("gotLimited IDs = [%s, %s], want oldest [%s, %s]", gotLimited[0].ID, gotLimited[1].ID, createdIDs[0], createdIDs[1])
	}

	gotDefault, err := cs.ListExpiredProjectWorkspaceMigrations(ctx, now, 0)
	if err != nil {
		t.Fatalf("ListExpiredProjectWorkspaceMigrations(limit=0): %v", err)
	}
	if len(gotDefault) != 5 {
		t.Fatalf("len(gotDefault) = %d, want 5", len(gotDefault))
	}
}
