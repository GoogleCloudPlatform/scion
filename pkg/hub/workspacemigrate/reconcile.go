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

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

// launchWorker runs fn on a goroutine tracked by s.wg using s.baseCtx. If
// Shutdown has already begun, fn is not started and the row's lease will be
// reclaimed by another replica or the next restart.
func (s *Service) launchWorker(fn func(context.Context)) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.wg.Add(1)
	s.mu.Unlock()

	go func() {
		defer s.wg.Done()
		fn(s.baseCtx)
	}()
}

var (
	errLeaseLost         = errors.New("workspace migration lease lost")
	errLeaseVerifyFailed = errors.New("workspace migration lease verification failed")
)

// verifyLeaseOwned confirms mig is still owned by its lease token by renewing
// its lease in the store. Called inside WithProvisionLock immediately before
// mutating disk state so a worker that waited on the lock after losing its
// lease never executes Move, FinalizeMove, or Rollback.
func (s *Service) verifyLeaseOwned(ctx context.Context, mig *store.ProjectWorkspaceMigration) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	renewed, err := s.deps.Migrations.RenewProjectWorkspaceMigrationLease(
		ctx, mig.ID, mig.LeaseOwner, s.now().Add(s.leaseTTL()),
	)
	if err != nil {
		return fmt.Errorf("%w: %w", errLeaseVerifyFailed, err)
	}
	if !renewed {
		slog.Warn("workspace migration: lease lost before disk mutation; aborting worker",
			"migration_id", mig.ID, "project_id", mig.ProjectID, "owner", mig.LeaseOwner)
		return errLeaseLost
	}
	return nil
}

// withLeaseRenewal returns a child context and a stop function that
// periodically renews migID's lease for leaseToken while the worker executes.
// If renewal fails because another execution took over the lease, or if the
// last confirmed local lease expiry deadline passes during renewal errors, the
// child context is cancelled to fence the stale worker.
func (s *Service) withLeaseRenewal(parent context.Context, migID, leaseToken string, initialExpiry *time.Time) (context.Context, func()) {
	workCtx, cancel := context.WithCancel(parent)
	interval := s.leaseRenewInterval()
	now := s.now()
	deadline := now.Add(s.leaseTTL())
	if initialExpiry != nil && !initialExpiry.IsZero() {
		deadline = initialExpiry.UTC()
	}
	done := make(chan struct{})

	remaining := deadline.Sub(now)
	if remaining <= 0 {
		slog.Warn("workspace migration: local lease deadline already expired; cancelling worker",
			"migration_id", migID, "owner", leaseToken)
		cancel()
		close(done)
		return workCtx, func() { cancel() }
	}

	go func() {
		defer close(done)
		expiryTimer := time.NewTimer(remaining)
		defer expiryTimer.Stop()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-workCtx.Done():
				return
			case <-expiryTimer.C:
				slog.Warn("workspace migration: local lease deadline expired; cancelling worker",
					"migration_id", migID, "owner", leaseToken)
				cancel()
				return
			case <-ticker.C:
				tickNow := s.now()
				rem := deadline.Sub(tickNow)
				if rem <= 0 {
					slog.Warn("workspace migration: local lease deadline expired; cancelling worker",
						"migration_id", migID, "owner", leaseToken)
					cancel()
					return
				}
				exp := tickNow.Add(s.leaseTTL())
				renewCtx, cancelRenew := context.WithTimeout(workCtx, rem)
				renewed, err := s.deps.Migrations.RenewProjectWorkspaceMigrationLease(renewCtx, migID, leaseToken, exp)
				renewTimedOut := errors.Is(renewCtx.Err(), context.DeadlineExceeded) && workCtx.Err() == nil
				cancelRenew()
				if err != nil {
					if workCtx.Err() != nil {
						return
					}
					if renewTimedOut || !s.now().Before(deadline) {
						slog.Warn("workspace migration: local lease deadline expired during renewal error; cancelling worker",
							"migration_id", migID, "owner", leaseToken, "error", err)
						cancel()
						return
					}
					slog.Warn("workspace migration: lease renewal error", "migration_id", migID, "owner", leaseToken, "error", err)
					continue
				}
				if !renewed {
					slog.Warn("workspace migration: lease lost; cancelling worker", "migration_id", migID, "owner", leaseToken)
					cancel()
					return
				}
				deadline = exp
				nextRem := deadline.Sub(s.now())
				if nextRem <= 0 {
					slog.Warn("workspace migration: local lease deadline expired after renewal; cancelling worker",
						"migration_id", migID, "owner", leaseToken)
					cancel()
					return
				}
				if !expiryTimer.Stop() {
					select {
					case <-expiryTimer.C:
					default:
					}
				}
				expiryTimer.Reset(nextRem)
			}
		}
	}()

	stop := func() {
		cancel()
		<-done
	}
	return workCtx, stop
}

func (s *Service) escalateNeedsAttention(ctx context.Context, mig *store.ProjectWorkspaceMigration, errCode, detail string) {
	if ctx.Err() != nil {
		return
	}
	if _, err := s.updateOwned(ctx, mig, store.WorkspaceMigrationStateUpdate{
		State:       store.WorkspaceMigrationStateNeedsAttention,
		Step:        store.WorkspaceMigrationStateNeedsAttention,
		ErrorCode:   errCode,
		ErrorDetail: detail,
		ClearLease:  true,
	}); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("workspace migration: failed to persist needs_attention state", "migration_id", mig.ID, "project_id", mig.ProjectID, "error", err)
	}
}

// Reconcile scans active workspace migrations whose leases have expired,
// atomically acquires each lease, and deterministically rolls forward or back
// based on the DB state and on-disk state (§1 Idempotency and resume).
//
// A row with a live lease held by another replica is never touched.
// Returns the number of expired rows acquired and processed.
func (s *Service) Reconcile(ctx context.Context) (int, error) {
	now := s.now()
	expired, err := s.deps.Migrations.ListExpiredProjectWorkspaceMigrations(ctx, now, s.reconcileBatchLimit())
	if err != nil {
		return 0, fmt.Errorf("list expired workspace migrations: %w", err)
	}

	processed := 0
	rowTimeout := s.reconcileRowTimeout()
	for _, row := range expired {
		if ctx.Err() != nil {
			return processed, ctx.Err()
		}
		acqNow := s.now()
		acquired, ok, err := s.deps.Migrations.AcquireProjectWorkspaceMigrationLease(
			ctx, row.ID, s.newLeaseToken(), acqNow, acqNow.Add(s.leaseTTL()),
		)
		if err != nil {
			slog.Warn("workspace migration reconciler: acquire lease failed", "migration_id", row.ID, "error", err)
			continue
		}
		if !ok || acquired == nil {
			// Another replica holds a live lease or beat us to takeover.
			continue
		}
		rowCtx, cancelRow := context.WithTimeout(ctx, rowTimeout)
		s.resume(rowCtx, acquired)
		cancelRow()
		processed++
	}
	return processed, nil
}

// resume deterministically finishes or rolls back a migration row whose lease
// has been acquired by this replica.
func (s *Service) resume(ctx context.Context, mig *store.ProjectWorkspaceMigration) {
	workCtx, stopRenew := s.withLeaseRenewal(ctx, mig.ID, mig.LeaseOwner, mig.LeaseExpiresAt)
	defer stopRenew()
	ctx = workCtx

	if s.deps.Projects == nil {
		s.markFailed(ctx, mig, "project_reader_missing", "project reader not configured for reconciler")
		return
	}
	project, err := s.deps.Projects.GetProject(ctx, mig.ProjectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			s.markFailed(ctx, mig, "project_not_found", "project no longer exists")
			return
		}
		slog.Warn("workspace migration reconciler: load project failed; leaving for next sweep", "migration_id", mig.ID, "project_id", mig.ProjectID, "error", err)
		return
	}

	// State "claimed": the move never started; fail cleanly with no disk side effects.
	if mig.State == store.WorkspaceMigrationStateClaimed {
		s.markFailed(ctx, mig, "lease_expired", "worker lease expired before workspace move started")
		return
	}

	if s.deps.ResolvePaths == nil {
		s.markFailed(ctx, mig, "paths_resolver_missing", "paths resolver not configured for reconciler")
		return
	}
	paths, err := s.deps.ResolvePaths(ctx, project, mig.PreserveAs)
	if err != nil {
		s.escalateNeedsAttention(ctx, mig, "resume_resolve_paths_failed", fmt.Sprintf("resolve paths on resume: %v", err))
		return
	}

	moveState, err := s.mover().InspectMoveState(ctx, paths)
	if err != nil {
		s.escalateNeedsAttention(ctx, mig, "resume_inspect_failed",
			fmt.Sprintf("inspect disk state on resume (source=%s, dest=%s): %v", paths.Source, paths.Dest, err))
		return
	}

	switch mig.State {
	case store.WorkspaceMigrationStateMoving:
		switch moveState {
		case MoveStateNotStarted:
			// Move did not start before crash: roll back (no rename needed).
			s.markFailed(ctx, mig, "lease_expired", "worker lease expired before workspace move started")
		case MoveStateCompleted:
			// Move finished on disk: under the provision lock, re-verify that
			// disk is still MoveStateCompleted before calling FinalizeMove so a
			// concurrent rollback between the outer inspect and lock entry
			// never mutates disk, and an already-finalized local backend (where
			// localFinalizeMarker was already removed) still rolls forward.
			errMoveStateChanged := errors.New("workspace move state changed before provision lock acquired")
			finalizeFn := func(lockCtx context.Context) error {
				if lErr := s.verifyLeaseOwned(lockCtx, mig); lErr != nil {
					return lErr
				}
				rechecked, rErr := s.mover().InspectMoveState(lockCtx, paths)
				if rErr != nil {
					return rErr
				}
				if rechecked != MoveStateCompleted {
					return errMoveStateChanged
				}
				return s.mover().FinalizeMove(lockCtx, paths)
			}
			var finErr error
			if s.deps.WithProvisionLock != nil {
				finErr = s.deps.WithProvisionLock(ctx, project, finalizeFn)
			} else {
				finErr = finalizeFn(ctx)
			}
			if errors.Is(finErr, errMoveStateChanged) {
				slog.Warn("workspace migration reconciler: disk state changed before provision lock entry; aborting resume",
					"migration_id", mig.ID, "project_id", mig.ProjectID)
				return
			}
			if errors.Is(finErr, errLeaseLost) {
				return
			}
			if errors.Is(finErr, errLeaseVerifyFailed) {
				slog.Warn("workspace migration reconciler: lease verification failed before finalize; leaving for next sweep",
					"migration_id", mig.ID, "project_id", mig.ProjectID, "error", finErr)
				return
			}
			if finErr != nil {
				if ctx.Err() != nil {
					return
				}
				s.rollback(ctx, project, mig, paths, "resume_move_finalize_failed", finErr)
				return
			}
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
				return
			}
			s.commitAndPublishWithMode(ctx, project, mig, paths, resumeRawRemote(project, mig), true)
		default:
			s.escalateNeedsAttention(ctx, mig, "resume_ambiguous_state",
				fmt.Sprintf("ambiguous workspace state on resume from moving (source=%s, dest=%s)", paths.Source, paths.Dest))
		}

	case store.WorkspaceMigrationStateCommitting:
		switch moveState {
		case MoveStateCompleted:
			// Move is done; roll forward by running the atomic DB commit.
			s.commitAndPublishWithMode(ctx, project, mig, paths, resumeRawRemote(project, mig), true)
		case MoveStateNotStarted:
			s.markFailed(ctx, mig, "lease_expired", "worker lease expired and workspace is still at source")
		default:
			s.escalateNeedsAttention(ctx, mig, "resume_ambiguous_state",
				fmt.Sprintf("ambiguous workspace state on resume from committing (source=%s, dest=%s)", paths.Source, paths.Dest))
		}

	case store.WorkspaceMigrationStateRollingBack:
		switch moveState {
		case MoveStateNotStarted:
			// Rollback already completed on disk before crash.
			errCode := mig.ErrorCode
			if errCode == "" {
				errCode = "rollback_completed"
			}
			errDetail := mig.ErrorDetail
			if errDetail == "" {
				errDetail = "rollback completed after worker lease expiry"
			}
			s.markFailed(ctx, mig, errCode, errDetail)
		case MoveStateCompleted:
			errCode := mig.ErrorCode
			if errCode == "" {
				errCode = "lease_expired"
			}
			cause := errors.New(mig.ErrorDetail)
			if mig.ErrorDetail == "" {
				cause = errors.New("resumed rollback after worker lease expiry")
			}
			s.rollback(ctx, project, mig, paths, errCode, cause)
		default:
			s.escalateNeedsAttention(ctx, mig, "resume_ambiguous_state",
				fmt.Sprintf("ambiguous workspace state on resume from rolling_back (source=%s, dest=%s)", paths.Source, paths.Dest))
		}
	}
}

// resumeRawRemote returns the best credential-stripped raw remote input for
// DeriveGitConfig when resuming a migration after a crash. It prefers
// mig.GitRemote whenever it carries a scheme or SCP syntax (preserving SSH/SCP
// remotes for non-git projects and explicit SSH overrides), and falls back to
// project.Labels[store.LabelCloneURL] only when mig.GitRemote is a schemeless
// canonical value (rows written before raw remote persistence).
func resumeRawRemote(project *store.Project, mig *store.ProjectWorkspaceMigration) string {
	stored := strings.TrimSpace(mig.GitRemote)
	if stored != "" && !isSchemelessCanonicalRemote(stored) {
		return util.StripGitURLCredentials(stored)
	}
	if project != nil && project.Labels != nil {
		if cloneURL := strings.TrimSpace(project.Labels[store.LabelCloneURL]); cloneURL != "" &&
			normalizeRemoteForCompare(cloneURL) == normalizeRemoteForCompare(stored) {
			return util.StripGitURLCredentials(cloneURL)
		}
	}
	return stored
}

// Resolve handles an admin's resolution of a migration stuck in needs_attention:
//   - "abandon": atomically transitions needs_attention -> failed, releasing the claim.
//   - "retry":   atomically transitions needs_attention -> rolling_back with a live
//     lease and retries rollback to restore the workspace (yielding failed on success
//     or returning to needs_attention with both paths on failure).
func (s *Service) Resolve(ctx context.Context, project *store.Project, migrationID string, req ResolveRequest) (*store.ProjectWorkspaceMigration, error) {
	if req.Action != ResolveActionRetry && req.Action != ResolveActionAbandon {
		return nil, fmt.Errorf("%w: action must be %q or %q", ErrInvalidRequest, ResolveActionRetry, ResolveActionAbandon)
	}
	mig, err := s.deps.Migrations.GetProjectWorkspaceMigration(ctx, migrationID)
	if err != nil {
		return nil, err
	}
	if mig.ProjectID != project.ID {
		return nil, store.ErrNotFound
	}
	if mig.State != store.WorkspaceMigrationStateNeedsAttention {
		return nil, fmt.Errorf("%w: migration is in state %q, expected %q", ErrInvalidState, mig.State, store.WorkspaceMigrationStateNeedsAttention)
	}

	now := s.now()
	if req.Action == ResolveActionAbandon {
		if mig.ErrorDetail != "" {
			slog.InfoContext(ctx, "workspace migration: admin abandoning needs_attention migration",
				"migration_id", mig.ID, "project_id", mig.ProjectID, "prior_error_detail", mig.ErrorDetail)
		}
		updated, ok, err := s.deps.Migrations.TransitionNeedsAttentionWorkspaceMigration(
			ctx, mig.ID, store.WorkspaceMigrationStateFailed, "", nil, &now, "abandoned_by_admin", "resolved by admin: abandoned",
		)
		if err != nil {
			return nil, fmt.Errorf("abandon workspace migration: %w", err)
		}
		if !ok {
			return nil, fmt.Errorf("%w: migration is no longer in %q", ErrInvalidState, store.WorkspaceMigrationStateNeedsAttention)
		}
		return updated, nil
	}

	if s.deps.ResolvePaths == nil {
		return nil, fmt.Errorf("paths resolver not configured for workspace migration resolve")
	}

	// Action == "retry": atomically take a fresh per-execution lease and
	// transition to rolling_back.
	leaseExp := now.Add(s.leaseTTL())
	priorCode := mig.ErrorCode
	if priorCode == "" {
		priorCode = "rollback_failed"
	}
	priorCause := extractOriginalCause(mig.ErrorDetail)
	if priorCause == "" {
		priorCause = "admin retry of failed rollback"
	}
	acquired, ok, err := s.deps.Migrations.TransitionNeedsAttentionWorkspaceMigration(
		ctx, mig.ID, store.WorkspaceMigrationStateRollingBack, s.newLeaseToken(), &leaseExp, nil, priorCode, safeFailureDetail(priorCode),
	)
	if err != nil {
		return nil, fmt.Errorf("retry workspace migration: %w", err)
	}
	if !ok {
		return nil, fmt.Errorf("%w: migration is no longer in %q", ErrInvalidState, store.WorkspaceMigrationStateNeedsAttention)
	}

	// Decouple post-CAS rollback from HTTP request cancellation so a client
	// disconnect cannot strand the row in rolling_back; bound by server
	// shutdown (s.baseCtx) and a finite timeout.
	rbBaseCtx, cancelTimeout := context.WithTimeout(s.baseCtx, 30*time.Second)
	defer cancelTimeout()

	paths, err := s.deps.ResolvePaths(rbBaseCtx, project, acquired.PreserveAs)
	if err != nil {
		s.escalateNeedsAttention(rbBaseCtx, acquired, "rollback_failed",
			fmt.Sprintf("retry resolve paths failed: %v", err))
		return acquired, nil
	}

	workCtx, stopRenew := s.withLeaseRenewal(rbBaseCtx, acquired.ID, acquired.LeaseOwner, acquired.LeaseExpiresAt)
	defer stopRenew()
	s.rollback(workCtx, project, acquired, paths, priorCode, errors.New(priorCause))

	if fresh, getErr := s.deps.Migrations.GetProjectWorkspaceMigration(rbBaseCtx, acquired.ID); getErr == nil && fresh != nil {
		return fresh, nil
	}
	return acquired, nil
}

// extractOriginalCause strips any prior "; rollback failed (...)" suffix and
// "original error (<code>): " wrapper so repeated failed Resolve(retry)
// attempts do not nest ErrorDetail.
func extractOriginalCause(detail string) string {
	if idx := strings.Index(detail, "; rollback failed ("); idx >= 0 {
		detail = detail[:idx]
	}
	if strings.HasPrefix(detail, "original error (") {
		if idx := strings.Index(detail, "): "); idx >= 0 {
			detail = detail[idx+3:]
		}
	}
	return strings.TrimSpace(detail)
}
