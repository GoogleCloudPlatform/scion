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
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// HandoffNote builds the exact hub-authored handoff note delivered to each
// reincarnated agent (design §1 step 5).
func HandoffNote(preserveAs, agentSlug string) string {
	if preserveAs == "" {
		preserveAs = DefaultPreserveAs
	}
	return fmt.Sprintf(
		"This project moved to clone per agent. Your previous workspace is at /scion-volumes/%s; your new /workspace is a fresh clone on scion/%s.",
		preserveAs, agentSlug,
	)
}

func agentStartedBefore(ag store.Agent, cutoff time.Time) bool {
	if !ag.StartedAt.IsZero() {
		return ag.StartedAt.Before(cutoff)
	}
	if !ag.Created.IsZero() {
		return ag.Created.Before(cutoff)
	}
	return true
}

// IsStaleRunningAgent reports whether ag is a running agent whose container
// started before the migration's commit timestamp ("still on the old
// workspace", design §4).
func IsStaleRunningAgent(ag store.Agent, completedAt time.Time) bool {
	if !IsRunningPhase(ag.Phase) {
		return false
	}
	if ag.DeletionState != "" || store.ReincarnationInFlight(ag.ReincarnationState) {
		return false
	}
	return agentStartedBefore(ag, completedAt)
}

func (s *Service) reincarnateConcurrency() int {
	if s.deps.ReincarnateConcurrency > 0 {
		return s.deps.ReincarnateConcurrency
	}
	return DefaultReincarnateConcurrency
}

func (s *Service) reincarnateStaleAfter() time.Duration {
	if s.deps.ReincarnateStaleAfter > 0 {
		return s.deps.ReincarnateStaleAfter
	}
	return DefaultReincarnateStaleAfter
}

func (s *Service) reincarnateBatchTimeout() time.Duration {
	if s.deps.ReincarnateBatchTimeout > 0 {
		return s.deps.ReincarnateBatchTimeout
	}
	return DefaultReincarnateBatchTimeout
}

func migrationCommitCutoff(mig *store.ProjectWorkspaceMigration) time.Time {
	if mig.CompletedAt != nil && !mig.CompletedAt.IsZero() {
		return mig.CompletedAt.UTC()
	}
	return mig.UpdatedAt.UTC()
}

// StaleAgents returns running agents in mig.ProjectID whose container started
// before the migration's completed_at timestamp, sorted deterministically by
// slug then ID. For uncommitted migrations it returns nil.
func (s *Service) StaleAgents(ctx context.Context, mig *store.ProjectWorkspaceMigration) ([]store.Agent, error) {
	if mig == nil || !isCommittedMigrationState(mig.State) || mig.CompletedAt == nil {
		return nil, nil
	}
	agents, err := s.listAllProjectAgents(ctx, mig.ProjectID)
	if err != nil {
		return nil, err
	}
	cutoff := migrationCommitCutoff(mig)
	var stale []store.Agent
	for _, ag := range agents {
		if IsStaleRunningAgent(ag, cutoff) {
			stale = append(stale, ag)
		}
	}
	sortAgentsDeterministically(stale)
	return stale, nil
}

// PopulateStaleAgents computes and fills StaleAgentCount and StaleAgentIDs on
// mig. It is a no-op for nil or uncommitted migrations.
func (s *Service) PopulateStaleAgents(ctx context.Context, mig *store.ProjectWorkspaceMigration) error {
	if mig == nil || !isCommittedMigrationState(mig.State) || mig.CompletedAt == nil {
		return nil
	}
	stale, err := s.StaleAgents(ctx, mig)
	if err != nil {
		return err
	}
	mig.StaleAgentCount = len(stale)
	if len(stale) > 0 {
		ids := make([]string, len(stale))
		for i, ag := range stale {
			ids[i] = ag.ID
		}
		mig.StaleAgentIDs = ids
	} else {
		mig.StaleAgentIDs = nil
	}
	return nil
}

// ReincarnateBatch runs a post-commit batch reincarnation for an already
// committed migration (POST /api/v1/projects/{id}/workspace-migrations/{mid}/reincarnate).
// The transition into "reincarnating" uses an atomic compare-and-set in the
// store that stamps a fresh worker lease so concurrent requests cannot both
// run, while an abandoned "reincarnating" row (expired lease, or nil lease
// with updated_at older than ReincarnateStaleAfter) can be recovered.
func (s *Service) ReincarnateBatch(ctx context.Context, project *store.Project, migrationID string, req ReincarnateRequest) (*store.ProjectWorkspaceMigration, error) {
	if project == nil {
		return nil, store.ErrNotFound
	}
	scope, err := ValidateBatchReincarnateScope(req.Scope)
	if err != nil {
		return nil, err
	}

	now := s.now()
	staleBefore := now.Add(-s.reincarnateStaleAfter())
	leaseToken := s.newLeaseToken()
	leaseExp := now.Add(s.leaseTTL())
	mig, err := s.deps.Migrations.StartProjectWorkspaceMigrationReincarnation(ctx, project.ID, migrationID, scope, now, staleBefore, leaseToken, leaseExp)
	if err != nil {
		if errors.Is(err, store.ErrVersionConflict) {
			cur, getErr := s.deps.Migrations.GetProjectWorkspaceMigration(ctx, migrationID)
			if getErr == nil && cur != nil {
				if cur.State == store.WorkspaceMigrationStateReincarnating {
					return nil, ErrReincarnationInProgress
				}
				return nil, fmt.Errorf("%w: migration is in state %q", ErrMigrationNotCommitted, cur.State)
			}
			return nil, ErrReincarnationInProgress
		}
		return nil, err
	}

	if s.syncExecution() {
		workCtx, stopRenew := s.withLeaseRenewal(ctx, mig.ID, mig.LeaseOwner, mig.LeaseExpiresAt)
		defer stopRenew()
		s.runReincarnating(workCtx, mig, scope)
		if fresh, getErr := s.deps.Migrations.GetProjectWorkspaceMigration(ctx, mig.ID); getErr == nil && fresh != nil {
			mig = fresh
		}
		if pErr := s.PopulateStaleAgents(ctx, mig); pErr != nil {
			slog.Warn("workspace migration: failed to populate stale agents",
				"migration_id", mig.ID, "project_id", mig.ProjectID, "error", pErr)
		}
		return mig, nil
	}

	workerMig := cloneMigration(mig)
	s.launchWorker(func(shutdownCtx context.Context) {
		baseCtx, cancel := deriveWorkerContext(ctx, shutdownCtx)
		defer cancel()
		workCtx, stopRenew := s.withLeaseRenewal(baseCtx, workerMig.ID, workerMig.LeaseOwner, workerMig.LeaseExpiresAt)
		defer stopRenew()
		s.runReincarnating(workCtx, workerMig, scope)
	})

	if pErr := s.PopulateStaleAgents(ctx, mig); pErr != nil {
		slog.Warn("workspace migration: failed to populate stale agents",
			"migration_id", mig.ID, "project_id", mig.ProjectID, "error", pErr)
	}
	return mig, nil
}

// runReincarnating executes design §1 step 5: reincarnates every agent in scope
// with a bounded concurrency limit (default 4), recording each outcome from its
// reincarnation record. It never rolls back the migration, respects worker
// lease fencing on every state/progress write (aborting immediately if the
// lease is lost or shutdown cancels ctx), recovers panics in both the
// orchestrator and per-agent workers, and derives the final state (completed vs
// completed_with_warnings) from the latest outcome per agent across all
// recorded reincarnations.
func (s *Service) runReincarnating(ctx context.Context, mig *store.ProjectWorkspaceMigration, scope string) {
	ctx, cancelBatchCeiling := context.WithTimeout(ctx, s.reincarnateBatchTimeout())
	defer cancelBatchCeiling()

	defer func() {
		if r := recover(); r != nil {
			slog.Error("workspace migration: panic in batch reincarnation orchestrator",
				"migration_id", mig.ID, "project_id", mig.ProjectID,
				"panic", r, "stack", string(debug.Stack()))
			if ctx.Err() != nil {
				return
			}
			if _, uErr := s.updateOwned(ctx, mig, store.WorkspaceMigrationStateUpdate{
				State:             store.WorkspaceMigrationStateCompletedWithWarnings,
				Step:              store.WorkspaceMigrationStateCompletedWithWarnings,
				ErrorCode:         "reincarnation_panic",
				ErrorDetail:       fmt.Sprintf("panic during batch reincarnation: %v", r),
				CompletedAt:       mig.CompletedAt,
				ClearLease:        true,
				SetReincarnations: true,
				Reincarnations:    mig.Reincarnations,
			}); uErr != nil && !errors.Is(uErr, context.Canceled) {
				slog.Error("workspace migration: failed to persist panic recovery state",
					"migration_id", mig.ID, "project_id", mig.ProjectID, "error", uErr)
			}
		}
	}()

	if ctx.Err() != nil {
		return
	}

	agents, err := s.listAllProjectAgents(ctx, mig.ProjectID)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		if _, uErr := s.updateOwned(ctx, mig, store.WorkspaceMigrationStateUpdate{
			State:             store.WorkspaceMigrationStateCompletedWithWarnings,
			Step:              store.WorkspaceMigrationStateCompletedWithWarnings,
			ErrorCode:         "reincarnation_list_failed",
			ErrorDetail:       fmt.Sprintf("failed to list agents for batch reincarnation: %v", err),
			CompletedAt:       mig.CompletedAt,
			ClearLease:        true,
			SetReincarnations: true,
			Reincarnations:    mig.Reincarnations,
		}); uErr != nil && !errors.Is(uErr, context.Canceled) {
			slog.Error("workspace migration: failed to persist reincarnation list error",
				"migration_id", mig.ID, "project_id", mig.ProjectID, "error", uErr)
		}
		return
	}

	cutoff := migrationCommitCutoff(mig)
	var targets []store.Agent
	for _, ag := range agents {
		switch scope {
		case ReincarnateScopeRunning:
			if IsStaleRunningAgent(ag, cutoff) {
				targets = append(targets, ag)
			}
		case ReincarnateScopeAll:
			targets = append(targets, ag)
		}
	}
	sortAgentsDeterministically(targets)

	leaseLost := false
	if len(targets) > 0 {
		concurrency := s.reincarnateConcurrency()
		sem := make(chan struct{}, concurrency)

		batchCtx, cancelBatch := context.WithCancel(ctx)
		defer cancelBatch()

		var mu sync.Mutex
		var wg sync.WaitGroup

	spawnLoop:
		for _, ag := range targets {
			select {
			case <-batchCtx.Done():
				break spawnLoop
			case sem <- struct{}{}:
			}
			if batchCtx.Err() != nil {
				<-sem
				break spawnLoop
			}
			wg.Add(1)
			go func(target store.Agent) {
				defer wg.Done()
				defer func() { <-sem }()

				if batchCtx.Err() != nil {
					return
				}
				slug := target.Slug
				if slug == "" {
					slug = target.ID
				}
				res := s.callReincarnatorSafely(batchCtx, mig, target, HandoffNote(mig.PreserveAs, slug))
				if batchCtx.Err() != nil {
					return
				}

				entry := store.WorkspaceMigrationReincarnation{
					AgentID:         target.ID,
					ReincarnationID: res.ReincarnationID,
					Outcome:         res.Outcome,
					Detail:          res.Detail,
				}

				mu.Lock()
				if !leaseLost && batchCtx.Err() == nil {
					upsertReincarnationEntry(mig, entry)
					ok, uErr := s.updateOwned(batchCtx, mig, store.WorkspaceMigrationStateUpdate{
						State:             store.WorkspaceMigrationStateReincarnating,
						Step:              store.WorkspaceMigrationStateReincarnating,
						CompletedAt:       mig.CompletedAt,
						SetReincarnations: true,
						Reincarnations:    mig.Reincarnations,
					})
					if uErr == nil && !ok {
						leaseLost = true
						cancelBatch()
					}
				}
				mu.Unlock()
			}(ag)
		}
		wg.Wait()
	}

	if leaseLost || ctx.Err() != nil {
		return
	}

	// Derive final state from the latest outcome per agent across all recorded
	// reincarnations (including earlier batches whose failures have not yet been
	// resolved).
	failedAgents := collectFailedReincarnationAgents(mig.Reincarnations, agents)
	finalUpd := store.WorkspaceMigrationStateUpdate{
		State:             store.WorkspaceMigrationStateCompleted,
		Step:              store.WorkspaceMigrationStateCompleted,
		CompletedAt:       mig.CompletedAt,
		ClearLease:        true,
		SetReincarnations: true,
		Reincarnations:    mig.Reincarnations,
	}
	if len(failedAgents) > 0 {
		finalUpd.State = store.WorkspaceMigrationStateCompletedWithWarnings
		finalUpd.Step = store.WorkspaceMigrationStateCompletedWithWarnings
		finalUpd.ErrorCode = "reincarnation_failed"
		finalUpd.ErrorDetail = fmt.Sprintf("%d agent(s) failed to reincarnate: %s", len(failedAgents), strings.Join(failedAgents, ", "))
	}
	if _, uErr := s.updateOwned(ctx, mig, finalUpd); uErr != nil && !errors.Is(uErr, context.Canceled) {
		slog.Error("workspace migration: failed to persist final reincarnation state",
			"migration_id", mig.ID, "project_id", mig.ProjectID, "state", finalUpd.State, "error", uErr)
	}
}

func (s *Service) callReincarnatorSafely(ctx context.Context, mig *store.ProjectWorkspaceMigration, target store.Agent, handoff string) (res ReincarnateResult) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("workspace migration: panic in per-agent reincarnation worker",
				"migration_id", mig.ID, "project_id", mig.ProjectID, "agent_id", target.ID,
				"panic", r, "stack", string(debug.Stack()))
			res = ReincarnateResult{
				Outcome: store.WorkspaceMigrationReincarnationOutcomeFailed,
				Detail:  fmt.Sprintf("panic during reincarnation: %v", r),
			}
		}
	}()
	if s.deps.Reincarnator == nil {
		return ReincarnateResult{
			Outcome: store.WorkspaceMigrationReincarnationOutcomeFailed,
			Detail:  "reincarnate service unavailable",
		}
	}
	res = s.deps.Reincarnator.ReincarnateAgent(ctx, target, handoff)
	if res.Outcome == "" {
		res.Outcome = store.WorkspaceMigrationReincarnationOutcomeFailed
	}
	return res
}

// collectFailedReincarnationAgents returns the sorted display names (slug if
// available, else agent ID) for every live agent whose latest recorded
// reincarnation outcome is "failed". Entries whose agent no longer exists in
// agents (e.g. deleted after an earlier batch) are ignored for state
// aggregation while remaining preserved in mig.Reincarnations for history.
func collectFailedReincarnationAgents(entries []store.WorkspaceMigrationReincarnation, agents []store.Agent) []string {
	liveLabelByID := make(map[string]string, len(agents))
	for _, ag := range agents {
		label := ag.Slug
		if label == "" {
			label = ag.ID
		}
		liveLabelByID[ag.ID] = label
	}
	latestByAgent := make(map[string]string, len(entries))
	for _, e := range entries {
		latestByAgent[e.AgentID] = e.Outcome
	}
	var failed []string
	for agentID, outcome := range latestByAgent {
		if outcome != store.WorkspaceMigrationReincarnationOutcomeFailed {
			continue
		}
		label, alive := liveLabelByID[agentID]
		if !alive {
			continue
		}
		failed = append(failed, label)
	}
	sort.Strings(failed)
	return failed
}

func upsertReincarnationEntry(mig *store.ProjectWorkspaceMigration, entry store.WorkspaceMigrationReincarnation) {
	for i := range mig.Reincarnations {
		if mig.Reincarnations[i].AgentID == entry.AgentID {
			mig.Reincarnations[i] = entry
			return
		}
	}
	mig.Reincarnations = append(mig.Reincarnations, entry)
}

func sortAgentsDeterministically(agents []store.Agent) {
	sort.Slice(agents, func(i, j int) bool {
		if agents[i].Slug != agents[j].Slug {
			return agents[i].Slug < agents[j].Slug
		}
		return agents[i].ID < agents[j].ID
	})
}
