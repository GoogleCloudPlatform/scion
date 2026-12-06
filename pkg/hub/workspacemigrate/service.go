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
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Service orchestrates preflight, claim, move, commit, and rollback for
// in-place project workspace migrations.
type Service struct {
	deps Deps
}

// NewService constructs a workspace migration Service.
func NewService(deps Deps) *Service {
	return &Service{deps: deps}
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
	preflight, _, err := s.preflight(ctx, project, initiatorID, req)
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

	preflight, paths, err := s.preflight(ctx, project, initiatorID, req)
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
	mig := &store.ProjectWorkspaceMigration{
		ProjectID:        project.ID,
		FromMode:         string(project.SharingMode()),
		ToMode:           req.TargetMode,
		GitRemote:        normRemote,
		DefaultBranch:    resolvedBranch,
		PreserveAs:       req.PreserveAs,
		State:            store.WorkspaceMigrationStateClaimed,
		Step:             store.WorkspaceMigrationStateClaimed,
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

	if s.deps.SyncExecution {
		s.execute(ctx, project, mig, paths, rawRemote)
		if fresh, getErr := s.deps.Migrations.GetProjectWorkspaceMigration(ctx, mig.ID); getErr == nil && fresh != nil {
			mig = fresh
		}
	} else {
		bgCtx := context.WithoutCancel(ctx)
		go s.execute(bgCtx, project, mig, paths, rawRemote)
	}

	return &StartResult{Migration: mig, Preflight: preflight}, nil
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

// execute runs steps 1–4 of the workspace migration state machine (§1).
func (s *Service) execute(ctx context.Context, project *store.Project, mig *store.ProjectWorkspaceMigration, paths Paths, rawRemote string) {
	// Step 1 (claimed): re-read the project and re-read agent phases/states
	// using the same classification helper as preflight. Any failure here
	// exits cleanly with no filesystem side effects.
	if s.deps.Projects != nil {
		freshProj, err := s.deps.Projects.GetProject(ctx, project.ID)
		if err != nil {
			s.markFailed(ctx, mig, "project_recheck_failed", err.Error())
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
		s.markFailed(ctx, mig, "agent_recheck_failed", err.Error())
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
	mig.State = store.WorkspaceMigrationStateMoving
	mig.Step = store.WorkspaceMigrationStateMoving
	if err := s.deps.Migrations.UpdateProjectWorkspaceMigration(ctx, mig); err != nil {
		s.markFailed(ctx, mig, "state_update_failed", err.Error())
		return
	}

	var moved bool
	moveFn := func(lockCtx context.Context) error {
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
		// If Move failed before renaming, do not call Rollback (which could
		// touch a foreign destination directory); go straight to failed.
		if !moved {
			s.markFailed(ctx, mig, "move_failed", err.Error())
			return
		}
		s.rollback(ctx, project, mig, paths, "move_failed", err)
		return
	}

	// Step 3 (committing): single row-locked transaction updating project,
	// non-deleted agents' applied_config, and releasing the claim.
	mig.State = store.WorkspaceMigrationStateCommitting
	mig.Step = store.WorkspaceMigrationStateCommitting
	if err := s.deps.Migrations.UpdateProjectWorkspaceMigration(ctx, mig); err != nil {
		s.rollback(ctx, project, mig, paths, "state_update_failed", err)
		return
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

	completedAt := s.now()
	updatedProj, updatedMig, err := s.deps.Migrations.CommitProjectWorkspaceMigration(ctx, store.WorkspaceMigrationCommitInput{
		MigrationID:     mig.ID,
		ProjectID:       project.ID,
		GitRemote:       normRemote,
		Labels:          labels,
		AppendSharedDir: api.SharedDir{Name: mig.PreserveAs, ReadOnly: false},
		AgentGitClone:   cloneCfg,
		FinalState:      store.WorkspaceMigrationStateCompleted,
		CompletedAt:     &completedAt,
	})
	if err != nil {
		// If the DB applied the commit before returning an error (e.g. a
		// dropped connection on COMMIT), re-read the row and do NOT roll back
		// an already-committed migration.
		if freshMig, getErr := s.deps.Migrations.GetProjectWorkspaceMigration(ctx, mig.ID); getErr == nil && freshMig != nil && isCommittedMigrationState(freshMig.State) {
			*mig = *freshMig
			if s.deps.PublishProjectUpdated != nil && s.deps.Projects != nil {
				if freshProj, pErr := s.deps.Projects.GetProject(ctx, project.ID); pErr == nil && freshProj != nil {
					s.deps.PublishProjectUpdated(ctx, freshProj)
				}
			}
			return
		}
		s.rollback(ctx, project, mig, paths, "commit_failed", err)
		return
	}
	*mig = *updatedMig

	// Step 4: publish project update.
	if s.deps.PublishProjectUpdated != nil && updatedProj != nil {
		s.deps.PublishProjectUpdated(ctx, updatedProj)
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

func (s *Service) markFailed(ctx context.Context, mig *store.ProjectWorkspaceMigration, code, detail string) {
	now := s.now()
	mig.State = store.WorkspaceMigrationStateFailed
	mig.Step = store.WorkspaceMigrationStateFailed
	mig.ErrorCode = code
	mig.ErrorDetail = detail
	mig.CompletedAt = &now
	if err := s.deps.Migrations.UpdateProjectWorkspaceMigration(ctx, mig); err != nil {
		slog.Error("workspace migration: failed to persist failed state", "migration_id", mig.ID, "project_id", mig.ProjectID, "error", err)
	}
}

func (s *Service) rollback(ctx context.Context, project *store.Project, mig *store.ProjectWorkspaceMigration, paths Paths, errCode string, cause error) {
	mig.State = store.WorkspaceMigrationStateRollingBack
	mig.Step = store.WorkspaceMigrationStateRollingBack
	mig.ErrorCode = errCode
	mig.ErrorDetail = cause.Error()
	if err := s.deps.Migrations.UpdateProjectWorkspaceMigration(ctx, mig); err != nil {
		slog.Error("workspace migration: failed to persist rolling_back state", "migration_id", mig.ID, "project_id", mig.ProjectID, "error", err)
	}

	rbFn := func(lockCtx context.Context) error {
		return s.mover().Rollback(lockCtx, paths)
	}
	var rbErr error
	if s.deps.WithProvisionLock != nil {
		rbErr = s.deps.WithProvisionLock(ctx, project, rbFn)
	} else {
		rbErr = rbFn(ctx)
	}

	if rbErr != nil {
		// Rollback failed: keep the claim held in needs_attention with both paths.
		mig.State = store.WorkspaceMigrationStateNeedsAttention
		mig.Step = store.WorkspaceMigrationStateNeedsAttention
		mig.ErrorCode = "rollback_failed"
		mig.ErrorDetail = fmt.Sprintf("original error (%s): %v; rollback failed (source=%s, dest=%s): %v",
			errCode, cause, paths.Source, paths.Dest, rbErr)
		if err := s.deps.Migrations.UpdateProjectWorkspaceMigration(ctx, mig); err != nil {
			slog.Error("workspace migration: failed to persist needs_attention state", "migration_id", mig.ID, "project_id", mig.ProjectID, "error", err)
		}
		return
	}

	s.markFailed(ctx, mig, errCode, cause.Error())
}
