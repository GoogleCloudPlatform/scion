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

package workspacemigrate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

// Service orchestrates preflight, claim, move, commit, rollback, resume, and
// admin resolution for in-place project workspace migrations.
type Service struct {
	deps       Deps
	leaseOwner string

	mu      sync.Mutex
	closed  bool
	wg      sync.WaitGroup
	baseCtx context.Context
	cancel  context.CancelFunc
}

// NewService constructs a workspace migration Service.
func NewService(deps Deps) *Service {
	owner := deps.LeaseOwner
	if owner == "" {
		owner = uuid.New().String()
	}
	baseCtx, cancel := context.WithCancel(context.Background())
	return &Service{
		deps:       deps,
		leaseOwner: owner,
		baseCtx:    baseCtx,
		cancel:     cancel,
	}
}

// newLeaseToken mints a unique per-execution lease token (<instanceID>:<uuid>)
// so a same-replica takeover (reconciler sweep or admin retry) always fences
// any stalled worker from an earlier execution on the same hub process.
func (s *Service) newLeaseToken() string {
	return fmt.Sprintf("%s:%s", s.leaseOwner, uuid.NewString())
}

// Shutdown stops admitting new background workers and waits for tracked
// in-flight workers to finish cleanly before ctx expires. If ctx expires while
// workers are still running, it cancels their context and returns ctx.Err().
func (s *Service) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()

	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		s.cancel()
		return nil
	case <-ctx.Done():
		s.cancel()
		return ctx.Err()
	}
}

func (s *Service) syncExecution() bool {
	if s.deps.SyncExecutionFn != nil {
		return s.deps.SyncExecutionFn()
	}
	return s.deps.SyncExecution
}

func (s *Service) leaseTTL() time.Duration {
	if s.deps.LeaseTTL > 0 {
		return s.deps.LeaseTTL
	}
	return DefaultLeaseTTL
}

func (s *Service) leaseRenewInterval() time.Duration {
	ttl := s.leaseTTL()
	interval := s.deps.LeaseRenewInterval
	if interval <= 0 {
		interval = DefaultLeaseRenewInterval
	}
	if interval >= ttl {
		interval = ttl / 3
		if interval <= 0 {
			interval = time.Millisecond
		}
	}
	return interval
}

func (s *Service) reconcileBatchLimit() int {
	if s.deps.ReconcileBatchLimit > 0 {
		return s.deps.ReconcileBatchLimit
	}
	return DefaultReconcileBatchLimit
}

func (s *Service) reconcileRowTimeout() time.Duration {
	if s.deps.ReconcileRowTimeout > 0 {
		return s.deps.ReconcileRowTimeout
	}
	return DefaultReconcileRowTimeout
}

func (s *Service) executePreCommitTimeout() time.Duration {
	if s.deps.ExecutePreCommitTimeout > 0 {
		return s.deps.ExecutePreCommitTimeout
	}
	return DefaultExecutePreCommitTimeout
}

func (s *Service) mover() Mover {
	if s.deps.Mover != nil {
		return s.deps.Mover
	}
	return OSMover{}
}

func (s *Service) now() time.Time {
	if s.deps.Now != nil {
		return s.deps.Now().UTC().Truncate(time.Microsecond)
	}
	return time.Now().UTC().Truncate(time.Microsecond)
}

func (s *Service) supportedRunningRuntimes() map[string]bool {
	if s.deps.SupportedRunningRuntimesFn != nil {
		return s.deps.SupportedRunningRuntimesFn()
	}
	if s.deps.SupportedRunningRuntimes != nil {
		return s.deps.SupportedRunningRuntimes
	}
	return DefaultSupportedRunningRuntimes()
}

// DryRun validates and evaluates preflight without creating a migration row or
// touching disk.
func (s *Service) DryRun(ctx context.Context, project *store.Project, initiatorID string, req Request) (*DryRunResult, error) {
	if err := ValidateRequest(&req); err != nil {
		return nil, err
	}
	preflight, _, err := s.preflight(ctx, project, initiatorID, req, true)
	if err != nil {
		return nil, err
	}
	normRemote := preflight.ResolvedGitRemote
	if normRemote == "" {
		normRemote = req.GitRemote
		if s.deps.DeriveGitConfig != nil && req.GitRemote != "" {
			normRemote, _, _ = s.deps.DeriveGitConfig(req.GitRemote, preflight.ResolvedDefaultBranch)
		}
	}
	resolvedBranch := preflight.ResolvedDefaultBranch
	if resolvedBranch == "" {
		resolvedBranch = DefaultBranch
	}
	preview := &store.ProjectWorkspaceMigration{
		ProjectID:        project.ID,
		FromMode:         string(project.SharingMode()),
		ToMode:           req.TargetMode,
		GitRemote:        normRemote,
		DefaultBranch:    resolvedBranch,
		PreserveAs:       req.PreserveAs,
		State:            "dry_run",
		ReincarnateScope: req.Reincarnate,
		InitiatorID:      initiatorID,
	}
	return &DryRunResult{
		Migration: preview,
		Preflight: preflight.Checks,
	}, nil
}

// Start validates, checks idempotent replay, runs preflight, claims the
// migration row, and launches execution (asynchronously unless SyncExecution
// is enabled).
func (s *Service) Start(ctx context.Context, project *store.Project, initiatorID string, req Request) (*StartResult, error) {
	if err := ValidateRequest(&req); err != nil {
		return nil, err
	}

	effectiveRaw := req.GitRemote
	if effectiveRaw == "" && project != nil {
		effectiveRaw = project.GitRemote
	}
	replayRemote := effectiveRaw
	if replayRemote != "" {
		replayRemote = normalizeRemoteForCompare(replayRemote)
	}

	// Check for idempotent replay of an active migration with identical params.
	if active, err := s.deps.Migrations.GetActiveProjectWorkspaceMigration(ctx, project.ID); err == nil && active != nil {
		if sameParams(active, req, replayRemote) {
			return &StartResult{Migration: active, Replay: true}, nil
		}
	} else if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, fmt.Errorf("check active migration: %w", err)
	}

	preflight, paths, err := s.preflight(ctx, project, initiatorID, req, false)
	if err != nil {
		return nil, err
	}
	if preflight.Blocked {
		return &StartResult{Preflight: preflight}, ErrPreflightBlocked
	}

	normRemote := preflight.ResolvedGitRemote
	if normRemote == "" {
		normRemote = replayRemote
	}
	rawRemote := preflight.ResolvedRawRemote
	if rawRemote == "" {
		rawRemote = effectiveRaw
	}
	resolvedBranch := preflight.ResolvedDefaultBranch
	if resolvedBranch == "" {
		resolvedBranch = DefaultBranch
	}

	now := s.now()
	leaseExp := now.Add(s.leaseTTL())
	storedRemote := util.StripGitURLCredentials(strings.TrimSpace(rawRemote))
	if storedRemote == "" {
		storedRemote = normRemote
	}
	mig := &store.ProjectWorkspaceMigration{
		ProjectID:        project.ID,
		FromMode:         string(project.SharingMode()),
		ToMode:           req.TargetMode,
		GitRemote:        storedRemote,
		DefaultBranch:    resolvedBranch,
		PreserveAs:       req.PreserveAs,
		State:            store.WorkspaceMigrationStateClaimed,
		Step:             store.WorkspaceMigrationStateClaimed,
		LeaseOwner:       s.newLeaseToken(),
		LeaseExpiresAt:   &leaseExp,
		ReincarnateScope: req.Reincarnate,
		InitiatorID:      initiatorID,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if err := s.deps.Migrations.CreateProjectWorkspaceMigration(ctx, mig); err != nil {
		if errors.Is(err, store.ErrWorkspaceMigrationInProgress) {
			// Race: check if the winner has identical params (idempotent replay).
			if active, getErr := s.deps.Migrations.GetActiveProjectWorkspaceMigration(ctx, project.ID); getErr == nil && active != nil {
				if sameParams(active, req, normRemote) {
					return &StartResult{Migration: active, Replay: true}, nil
				}
				preflight.add(PreflightCheck{
					Check:  CheckMigrationActive,
					Status: CheckStatusBlock,
					Detail: fmt.Sprintf("workspace migration %s is already active (state: %s)", active.ID, active.State),
				})
				return &StartResult{Preflight: preflight}, ErrPreflightBlocked
			}
		}
		return nil, fmt.Errorf("claim workspace migration: %w", err)
	}

	if s.syncExecution() {
		s.execute(ctx, project, mig, paths, rawRemote)
		if fresh, getErr := s.deps.Migrations.GetProjectWorkspaceMigration(ctx, mig.ID); getErr == nil && fresh != nil {
			mig = fresh
		}
		if pErr := s.PopulateStaleAgents(ctx, mig); pErr != nil {
			slog.Warn("workspace migration: failed to populate stale agents",
				"migration_id", mig.ID, "project_id", mig.ProjectID, "error", pErr)
		}
	} else {
		// Pass a deep copy to the background worker so the caller's
		// StartResult.Migration snapshot is never concurrently mutated.
		// Derive the worker context from ctx's values (preserving caller
		// identity for post-commit batch reincarnation) while binding its
		// cancellation to Service.Shutdown via shutdownCtx.
		workerMig := cloneMigration(mig)
		s.launchWorker(func(shutdownCtx context.Context) {
			workCtx, cancel := deriveWorkerContext(ctx, shutdownCtx)
			defer cancel()
			s.execute(workCtx, project, workerMig, paths, rawRemote)
		})
	}

	return &StartResult{Migration: mig, Preflight: preflight}, nil
}

func cloneMigration(m *store.ProjectWorkspaceMigration) *store.ProjectWorkspaceMigration {
	if m == nil {
		return nil
	}
	cp := *m
	if m.LeaseExpiresAt != nil {
		t := *m.LeaseExpiresAt
		cp.LeaseExpiresAt = &t
	}
	if m.CompletedAt != nil {
		t := *m.CompletedAt
		cp.CompletedAt = &t
	}
	if len(m.Reincarnations) > 0 {
		cp.Reincarnations = append([]store.WorkspaceMigrationReincarnation(nil), m.Reincarnations...)
	}
	return &cp
}

func sameParams(active *store.ProjectWorkspaceMigration, req Request, normRemote string) bool {
	branchMatch := req.DefaultBranch == "" || active.DefaultBranch == req.DefaultBranch
	remoteMatch := normalizeRemoteForCompare(active.GitRemote) == normRemote || (req.GitRemote != "" && active.GitRemote == req.GitRemote)
	return active.ToMode == req.TargetMode &&
		remoteMatch &&
		branchMatch &&
		active.PreserveAs == req.PreserveAs &&
		active.ReincarnateScope == req.Reincarnate
}

// execute runs steps 1–5 of the workspace migration state machine (§1).
// Pre-commit phases (claimed -> moving -> committing / rollback) are bounded
// by ExecutePreCommitTimeout; post-commit step 5 (runReincarnating) runs under
// workCtx so lease renewal and shutdown cancellation apply without cutting off
// legitimate batch reincarnations.
func (s *Service) execute(ctx context.Context, project *store.Project, mig *store.ProjectWorkspaceMigration, paths Paths, rawRemote string) {
	workCtx, stopRenew := s.withLeaseRenewal(ctx, mig.ID, mig.LeaseOwner, mig.LeaseExpiresAt)
	defer stopRenew()

	preCommitCtx, cancelPreCommit := context.WithTimeout(workCtx, s.executePreCommitTimeout())
	defer cancelPreCommit()
	ctx = preCommitCtx
	// Step 1 (claimed): re-read the project and re-read agent phases/states
	// using the same classification helper as preflight. Any failure here
	// exits cleanly with no filesystem side effects.
	if s.deps.Projects != nil {
		freshProj, err := s.deps.Projects.GetProject(ctx, project.ID)
		if err != nil {
			slog.ErrorContext(ctx, "workspace migration: project recheck failed",
				"migration_id", mig.ID, "project_id", mig.ProjectID, "error", err)
			s.markFailed(ctx, mig, "project_recheck_failed", safeFailureDetail("project_recheck_failed"))
			return
		}
		if freshProj.Slug != project.Slug {
			s.markFailed(ctx, mig, "project_changed", fmt.Sprintf("project slug changed from %q to %q before move; retry migration", project.Slug, freshProj.Slug))
			return
		}
		snapRemote := strings.TrimSpace(project.GitRemote)
		freshRemote := strings.TrimSpace(freshProj.GitRemote)
		if snapRemote == "" {
			if freshRemote != "" {
				s.markFailed(ctx, mig, CheckRemoteInvalid, fmt.Sprintf("project git_remote was added (%q) before move; retry migration", normalizeRemoteForCompare(freshRemote)))
				return
			}
		} else {
			if freshRemote == "" {
				s.markFailed(ctx, mig, CheckRemoteInvalid, "project git_remote was removed before move; retry migration")
				return
			}
			normFresh := normalizeRemoteForCompare(freshRemote)
			normSnap := normalizeRemoteForCompare(snapRemote)
			normMig := normalizeRemoteForCompare(mig.GitRemote)
			if normFresh != normSnap || normFresh != normMig {
				s.markFailed(ctx, mig, CheckRemoteInvalid, fmt.Sprintf("project git_remote changed to %q before move (expected %q); retry migration", normFresh, normSnap))
				return
			}
		}
		if freshProj.SharingMode() != store.SharingModeSharedPlain {
			s.markFailed(ctx, mig, CheckNotSharedWorkspace, fmt.Sprintf("project workspace mode changed to %q before move", freshProj.SharingMode()))
			return
		}
		for _, sd := range freshProj.SharedDirs {
			if sd.Name == mig.PreserveAs {
				s.markFailed(ctx, mig, CheckPreserveDirConflict, fmt.Sprintf("shared directory %q is already declared on this project", mig.PreserveAs))
				return
			}
		}
	}

	agents, err := s.listAllProjectAgents(ctx, project.ID)
	if err != nil {
		slog.ErrorContext(ctx, "workspace migration: agent recheck failed",
			"migration_id", mig.ID, "project_id", mig.ProjectID, "error", err)
		s.markFailed(ctx, mig, "agent_recheck_failed", safeFailureDetail("agent_recheck_failed"))
		return
	}
	cls := classifyAgents(agents, s.supportedRunningRuntimes(), s.deps.BrokerOS)
	if blocked, detail, _ := transitioningBlock(cls); blocked {
		s.markFailed(ctx, mig, CheckAgentsTransitioning, detail)
		return
	}
	if len(cls.unsupportedRuntime) > 0 {
		s.markFailed(ctx, mig, CheckRunningUnsupportedRuntime, fmt.Sprintf("stop running agent(s) on unsupported runtime(s) before migrating: %s", strings.Join(cls.unsupportedRuntime, ", ")))
		return
	}

	// Step 2 (moving): hold provision lock and rename workspace -> shared-dirs/<preserveAs>.
	if ok, err := s.updateOwned(ctx, mig, store.WorkspaceMigrationStateUpdate{
		State: store.WorkspaceMigrationStateMoving,
		Step:  store.WorkspaceMigrationStateMoving,
	}); err != nil {
		if ctx.Err() != nil {
			return
		}
		slog.ErrorContext(ctx, "workspace migration: state update to moving failed",
			"migration_id", mig.ID, "project_id", mig.ProjectID, "error", err)
		s.markFailed(ctx, mig, "state_update_failed", safeFailureDetail("state_update_failed"))
		return
	} else if !ok {
		return
	}

	var moved bool
	moveFn := func(lockCtx context.Context) error {
		if lErr := s.verifyLeaseOwned(lockCtx, mig); lErr != nil {
			return lErr
		}
		var mErr error
		moved, mErr = s.mover().Move(lockCtx, paths)
		return mErr
	}
	if s.deps.WithProvisionLock != nil {
		err = s.deps.WithProvisionLock(ctx, project, moveFn)
	} else {
		err = moveFn(ctx)
	}
	if err != nil {
		// If our context was cancelled (lease lost, timeout, or shutdown), or
		// lease re-verification failed inside the provision lock, stop cleanly
		// without touching disk or clobbering another replica's work.
		if ctx.Err() != nil || errors.Is(err, errLeaseLost) {
			return
		}
		if errors.Is(err, errLeaseVerifyFailed) {
			slog.Warn("workspace migration: lease verification failed before move; leaving for reconciler",
				"migration_id", mig.ID, "project_id", mig.ProjectID, "error", err)
			return
		}
		// If Move failed before renaming, do not call Rollback (which could
		// touch a foreign destination directory); go straight to failed.
		if !moved {
			slog.ErrorContext(ctx, "workspace migration: move failed before rename",
				"migration_id", mig.ID, "project_id", mig.ProjectID,
				"source", paths.Source, "dest", paths.Dest, "error", err)
			s.markFailed(ctx, mig, "move_failed", safeFailureDetail("move_failed"))
			return
		}
		s.rollback(ctx, project, mig, paths, "move_failed", err)
		return
	}

	// Step 3 (committing): single row-locked transaction updating project,
	// non-deleted agents' applied_config, and releasing the claim.
	if ok, err := s.updateOwned(ctx, mig, store.WorkspaceMigrationStateUpdate{
		State: store.WorkspaceMigrationStateCommitting,
		Step:  store.WorkspaceMigrationStateCommitting,
	}); err != nil {
		if ctx.Err() != nil {
			return
		}
		s.rollback(ctx, project, mig, paths, "state_update_failed", err)
		return
	} else if !ok {
		// Lease lost to another replica: stop without rolling back disk.
		return
	}

	shouldReincarnate := s.commitAndPublish(preCommitCtx, project, mig, paths, rawRemote)
	cancelPreCommit()
	if shouldReincarnate {
		s.runReincarnating(workCtx, mig, mig.ReincarnateScope)
	}
}

func (s *Service) commitAndPublish(ctx context.Context, project *store.Project, mig *store.ProjectWorkspaceMigration, paths Paths, rawRemote string) bool {
	return s.commitAndPublishWithMode(ctx, project, mig, paths, rawRemote, false)
}

func (s *Service) commitAndPublishWithMode(ctx context.Context, project *store.Project, mig *store.ProjectWorkspaceMigration, paths Paths, rawRemote string, backgroundResume bool) bool {
	if ctx.Err() != nil {
		return false
	}
	normRemote, labels, cloneCfg := mig.GitRemote, map[string]string{
		store.LabelWorkspaceMode: store.WorkspaceModePerAgent,
		store.LabelDefaultBranch: mig.DefaultBranch,
	}, (*api.GitCloneConfig)(nil)
	if s.deps.DeriveGitConfig != nil {
		deriveInput := rawRemote
		if deriveInput == "" {
			deriveInput = mig.GitRemote
		}
		normRemote, labels, cloneCfg = s.deps.DeriveGitConfig(deriveInput, mig.DefaultBranch)
	}

	finalState := store.WorkspaceMigrationStateCompleted
	var commitErrCode, commitErrDetail string
	if mig.ReincarnateScope != "" && mig.ReincarnateScope != ReincarnateScopeNone {
		if backgroundResume {
			// Background reconciler roll-forward has no caller identity for
			// per-agent lifecycle authorization; settle directly to
			// completed_with_warnings so an authorized user can trigger batch
			// reincarnation explicitly.
			finalState = store.WorkspaceMigrationStateCompletedWithWarnings
			commitErrCode = "reincarnate_requires_user"
			commitErrDetail = fmt.Sprintf(
				"migration committed during background recovery without a user context; trigger batch reincarnation via POST /api/v1/projects/%s/workspace-migrations/%s/reincarnate",
				project.ID, mig.ID,
			)
		} else {
			finalState = store.WorkspaceMigrationStateReincarnating
		}
	}

	completedAt := s.now()
	updatedProj, updatedMig, err := s.deps.Migrations.CommitProjectWorkspaceMigration(ctx, store.WorkspaceMigrationCommitInput{
		MigrationID:     mig.ID,
		ProjectID:       project.ID,
		GitRemote:       normRemote,
		Labels:          labels,
		AppendSharedDir: api.SharedDir{Name: mig.PreserveAs, ReadOnly: false},
		AgentGitClone:   cloneCfg,
		FinalState:      finalState,
		ErrorCode:       commitErrCode,
		ErrorDetail:     commitErrDetail,
		CompletedAt:     &completedAt,
		LeaseOwner:      mig.LeaseOwner,
	})
	if err != nil {
		// If our context was cancelled (lease lost, timeout, or shutdown), stop
		// without rolling back disk.
		if ctx.Err() != nil {
			return false
		}
		// If the DB applied the commit before returning an error (e.g. a
		// dropped connection on COMMIT), re-read the row and do NOT roll back
		// an already-committed migration.
		if freshMig, getErr := s.deps.Migrations.GetProjectWorkspaceMigration(ctx, mig.ID); getErr == nil && freshMig != nil {
			if isCommittedMigrationState(freshMig.State) {
				prevOwner := mig.LeaseOwner
				*mig = *freshMig
				if s.deps.PublishProjectUpdated != nil && s.deps.Projects != nil {
					if freshProj, pErr := s.deps.Projects.GetProject(ctx, project.ID); pErr == nil && freshProj != nil {
						s.deps.PublishProjectUpdated(ctx, freshProj)
					}
				}
				return !backgroundResume && mig.State == store.WorkspaceMigrationStateReincarnating && mig.LeaseOwner == prevOwner
			}
			// If another replica took over the lease (or already finished and
			// cleared LeaseOwner), stop without rolling back its work.
			if errors.Is(err, store.ErrVersionConflict) && freshMig.LeaseOwner != mig.LeaseOwner {
				slog.Warn("workspace migration: lease lost before commit; aborting stale worker", "migration_id", mig.ID, "owner", mig.LeaseOwner, "current_owner", freshMig.LeaseOwner, "current_state", freshMig.State)
				return false
			}
		}
		s.rollback(ctx, project, mig, paths, "commit_failed", err)
		return false
	}
	*mig = *updatedMig

	// Step 4: publish project update.
	if s.deps.PublishProjectUpdated != nil && updatedProj != nil {
		s.deps.PublishProjectUpdated(ctx, updatedProj)
	}

	// Step 5 (optional): post-commit batch reincarnation runs in the caller
	// under workCtx after the pre-commit timeout is released.
	return !backgroundResume && mig.State == store.WorkspaceMigrationStateReincarnating
}

// deriveWorkerContext returns a context that inherits values from reqCtx (such
// as caller identity for per-agent reincarnation authz) without inheriting
// reqCtx's HTTP cancellation, while cancelling whenever shutdownCtx cancels.
func deriveWorkerContext(reqCtx, shutdownCtx context.Context) (context.Context, func()) {
	valCtx := context.WithoutCancel(reqCtx)
	workCtx, cancel := context.WithCancel(valCtx)
	stopAfter := context.AfterFunc(shutdownCtx, cancel)
	return workCtx, func() {
		stopAfter()
		cancel()
	}
}

func isCommittedMigrationState(st string) bool {
	switch st {
	case store.WorkspaceMigrationStateCompleted,
		store.WorkspaceMigrationStateCompletedWithWarnings,
		store.WorkspaceMigrationStateReincarnating:
		return true
	default:
		return false
	}
}

// updateOwned applies a lease-fenced state transition to mig, preserving the
// DB's renewed lease_expires_at unless upd.ClearLease is set. Returns
// (false, nil) if ctx is cancelled or another replica took over the lease.
func (s *Service) updateOwned(ctx context.Context, mig *store.ProjectWorkspaceMigration, upd store.WorkspaceMigrationStateUpdate) (bool, error) {
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	ok, err := s.deps.Migrations.UpdateOwnedProjectWorkspaceMigration(ctx, mig.ID, mig.LeaseOwner, upd)
	if err != nil {
		return false, err
	}
	if !ok {
		slog.Warn("workspace migration: lease lost during state transition; aborting worker",
			"migration_id", mig.ID, "project_id", mig.ProjectID, "owner", mig.LeaseOwner, "target_state", upd.State)
		return false, nil
	}
	mig.State = upd.State
	mig.Step = upd.Step
	mig.ErrorCode = upd.ErrorCode
	mig.ErrorDetail = upd.ErrorDetail
	mig.CompletedAt = upd.CompletedAt
	if upd.ClearLease {
		mig.LeaseOwner = ""
		mig.LeaseExpiresAt = nil
	}
	if upd.SetReincarnations {
		mig.Reincarnations = append([]store.WorkspaceMigrationReincarnation(nil), upd.Reincarnations...)
	}
	return true, nil
}

func (s *Service) markFailed(ctx context.Context, mig *store.ProjectWorkspaceMigration, code, detail string) {
	if ctx.Err() != nil {
		return
	}
	now := s.now()
	if _, err := s.updateOwned(ctx, mig, store.WorkspaceMigrationStateUpdate{
		State:       store.WorkspaceMigrationStateFailed,
		Step:        store.WorkspaceMigrationStateFailed,
		ErrorCode:   code,
		ErrorDetail: detail,
		CompletedAt: &now,
		ClearLease:  true,
	}); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("workspace migration: failed to persist failed state", "migration_id", mig.ID, "project_id", mig.ProjectID, "error", err)
	}
}

// safeFailureDetail returns a path-free summary for persisted non-needs_attention
// failure states. Raw host paths and underlying errors are logged server-side.
func safeFailureDetail(code string) string {
	switch code {
	case "move_failed":
		return "failed to move project workspace directory"
	case "commit_failed":
		return "failed to commit migrated project state"
	case "resume_move_finalize_failed":
		return "failed to finalize project workspace move during recovery"
	case "state_update_failed":
		return "failed to update workspace migration state"
	case "project_recheck_failed":
		return "failed to re-read project before workspace move"
	case "agent_recheck_failed":
		return "failed to re-read project agents before workspace move"
	default:
		return "workspace migration failed"
	}
}

func (s *Service) rollback(ctx context.Context, project *store.Project, mig *store.ProjectWorkspaceMigration, paths Paths, errCode string, cause error) {
	if ctx.Err() != nil {
		return
	}
	slog.ErrorContext(ctx, "workspace migration: rolling back workspace move",
		"migration_id", mig.ID, "project_id", mig.ProjectID, "error_code", errCode,
		"source", paths.Source, "dest", paths.Dest, "error", cause)
	safeDetail := safeFailureDetail(errCode)
	// Fence on lease_owner BEFORE touching disk so a stale worker whose lease
	// was taken over by another replica never rolls back active/committed work.
	ok, err := s.updateOwned(ctx, mig, store.WorkspaceMigrationStateUpdate{
		State:       store.WorkspaceMigrationStateRollingBack,
		Step:        store.WorkspaceMigrationStateRollingBack,
		ErrorCode:   errCode,
		ErrorDetail: safeDetail,
	})
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			slog.Error("workspace migration: failed to persist rolling_back state; skipping disk rollback", "migration_id", mig.ID, "project_id", mig.ProjectID, "error", err)
		}
		return
	}
	if !ok {
		return
	}

	rbFn := func(lockCtx context.Context) error {
		if lErr := s.verifyLeaseOwned(lockCtx, mig); lErr != nil {
			return lErr
		}
		return s.mover().Rollback(lockCtx, paths)
	}
	var rbErr error
	if s.deps.WithProvisionLock != nil {
		rbErr = s.deps.WithProvisionLock(ctx, project, rbFn)
	} else {
		rbErr = rbFn(ctx)
	}
	if ctx.Err() != nil || errors.Is(rbErr, errLeaseLost) {
		return
	}
	if errors.Is(rbErr, errLeaseVerifyFailed) {
		slog.Warn("workspace migration: lease verification failed before rollback; leaving for reconciler",
			"migration_id", mig.ID, "project_id", mig.ProjectID, "error", rbErr)
		return
	}

	if rbErr != nil {
		// Rollback failed: keep the claim held in needs_attention with both paths.
		s.escalateNeedsAttention(ctx, mig, "rollback_failed",
			fmt.Sprintf("original error (%s): %v; rollback failed (source=%s, dest=%s): %v",
				errCode, cause, paths.Source, paths.Dest, rbErr))
		return
	}

	s.markFailed(ctx, mig, errCode, safeDetail)
}
