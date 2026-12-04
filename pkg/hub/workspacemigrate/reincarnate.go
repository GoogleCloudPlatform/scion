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
	"fmt"
	"log/slog"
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
func (s *Service) ReincarnateBatch(ctx context.Context, project *store.Project, migrationID string, req ReincarnateRequest) (*store.ProjectWorkspaceMigration, error) {
	if project == nil {
		return nil, store.ErrNotFound
	}
	scope, err := ValidateBatchReincarnateScope(req.Scope)
	if err != nil {
		return nil, err
	}

	mig, err := s.deps.Migrations.GetProjectWorkspaceMigration(ctx, migrationID)
	if err != nil {
		return nil, err
	}
	if mig == nil || mig.ProjectID != project.ID {
		return nil, store.ErrNotFound
	}

	switch mig.State {
	case store.WorkspaceMigrationStateReincarnating:
		return nil, ErrReincarnationInProgress
	case store.WorkspaceMigrationStateCompleted, store.WorkspaceMigrationStateCompletedWithWarnings:
	default:
		return nil, fmt.Errorf("%w: migration is in state %q", ErrMigrationNotCommitted, mig.State)
	}

	mig.State = store.WorkspaceMigrationStateReincarnating
	mig.Step = store.WorkspaceMigrationStateReincarnating
	mig.ReincarnateScope = scope
	mig.ErrorCode = ""
	mig.ErrorDetail = ""
	if err := s.deps.Migrations.UpdateProjectWorkspaceMigration(ctx, mig); err != nil {
		return nil, fmt.Errorf("transition migration to reincarnating: %w", err)
	}

	if s.deps.SyncExecution {
		s.runReincarnating(ctx, mig, scope)
		if fresh, getErr := s.deps.Migrations.GetProjectWorkspaceMigration(ctx, mig.ID); getErr == nil && fresh != nil {
			mig = fresh
		}
		_ = s.PopulateStaleAgents(ctx, mig)
		return mig, nil
	}

	bgCtx := context.WithoutCancel(ctx)
	migCopy := *mig
	migCopy.Reincarnations = append([]store.WorkspaceMigrationReincarnation(nil), mig.Reincarnations...)
	go s.runReincarnating(bgCtx, &migCopy, scope)

	_ = s.PopulateStaleAgents(ctx, mig)
	return mig, nil
}

// runReincarnating executes design §1 step 5: reincarnates every agent in scope
// with a bounded concurrency limit (default 4), recording each outcome from its
// reincarnation record. It never rolls back the migration.
func (s *Service) runReincarnating(ctx context.Context, mig *store.ProjectWorkspaceMigration, scope string) {
	agents, err := s.listAllProjectAgents(ctx, mig.ProjectID)
	if err != nil {
		mig.State = store.WorkspaceMigrationStateCompletedWithWarnings
		mig.Step = store.WorkspaceMigrationStateCompletedWithWarnings
		mig.ErrorCode = "reincarnation_list_failed"
		mig.ErrorDetail = fmt.Sprintf("failed to list agents for batch reincarnation: %v", err)
		if uErr := s.deps.Migrations.UpdateProjectWorkspaceMigration(ctx, mig); uErr != nil {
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

	if len(targets) == 0 {
		mig.State = store.WorkspaceMigrationStateCompleted
		mig.Step = store.WorkspaceMigrationStateCompleted
		mig.ErrorCode = ""
		mig.ErrorDetail = ""
		if uErr := s.deps.Migrations.UpdateProjectWorkspaceMigration(ctx, mig); uErr != nil {
			slog.Error("workspace migration: failed to persist completed state after empty reincarnation batch",
				"migration_id", mig.ID, "project_id", mig.ProjectID, "error", uErr)
		}
		return
	}

	concurrency := s.reincarnateConcurrency()
	sem := make(chan struct{}, concurrency)

	var mu sync.Mutex
	var failedAgents []string
	var wg sync.WaitGroup

	for _, ag := range targets {
		wg.Add(1)
		go func(target store.Agent) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			slug := target.Slug
			if slug == "" {
				slug = target.ID
			}
			var res ReincarnateResult
			if s.deps.Reincarnator == nil {
				res = ReincarnateResult{
					Outcome: store.WorkspaceMigrationReincarnationOutcomeFailed,
					Detail:  "reincarnate service unavailable",
				}
			} else {
				res = s.deps.Reincarnator.ReincarnateAgent(ctx, target, HandoffNote(mig.PreserveAs, slug))
				if res.Outcome == "" {
					res.Outcome = store.WorkspaceMigrationReincarnationOutcomeFailed
				}
			}

			entry := store.WorkspaceMigrationReincarnation{
				AgentID:         target.ID,
				ReincarnationID: res.ReincarnationID,
				Outcome:         res.Outcome,
				Detail:          res.Detail,
			}

			mu.Lock()
			upsertReincarnationEntry(mig, entry)
			if res.Outcome == store.WorkspaceMigrationReincarnationOutcomeFailed {
				failedAgents = append(failedAgents, slug)
			}
			// Best-effort live progress persistence while reincarnating.
			_ = s.deps.Migrations.UpdateProjectWorkspaceMigration(ctx, mig)
			mu.Unlock()
		}(ag)
	}
	wg.Wait()

	sort.Strings(failedAgents)
	if len(failedAgents) > 0 {
		mig.State = store.WorkspaceMigrationStateCompletedWithWarnings
		mig.Step = store.WorkspaceMigrationStateCompletedWithWarnings
		mig.ErrorCode = "reincarnation_failed"
		mig.ErrorDetail = fmt.Sprintf("%d agent(s) failed to reincarnate: %s", len(failedAgents), strings.Join(failedAgents, ", "))
	} else {
		mig.State = store.WorkspaceMigrationStateCompleted
		mig.Step = store.WorkspaceMigrationStateCompleted
		mig.ErrorCode = ""
		mig.ErrorDetail = ""
	}
	if uErr := s.deps.Migrations.UpdateProjectWorkspaceMigration(ctx, mig); uErr != nil {
		slog.Error("workspace migration: failed to persist final reincarnation state",
			"migration_id", mig.ID, "project_id", mig.ProjectID, "state", mig.State, "error", uErr)
	}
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
