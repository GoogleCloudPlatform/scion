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

package entadapter

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"time"

	"entgo.io/ent/dialect"
	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/predicate"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/project"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/projectworkspacemigration"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// ProjectWorkspaceMigrationStore implements store.ProjectWorkspaceMigrationStore
// using Ent ORM.
type ProjectWorkspaceMigrationStore struct {
	client *ent.Client
	inTx   bool
}

// NewProjectWorkspaceMigrationStore creates a new Ent-backed
// ProjectWorkspaceMigrationStore.
func NewProjectWorkspaceMigrationStore(client *ent.Client) *ProjectWorkspaceMigrationStore {
	return &ProjectWorkspaceMigrationStore{client: client}
}

var _ store.ProjectWorkspaceMigrationStore = (*ProjectWorkspaceMigrationStore)(nil)
var _ store.ProjectWorkspaceMigrationStore = (*CompositeStore)(nil)

func workspaceMigrationFromEnt(row *ent.ProjectWorkspaceMigration) *store.ProjectWorkspaceMigration {
	if row == nil {
		return nil
	}
	m := &store.ProjectWorkspaceMigration{
		ID:               row.ID.String(),
		ProjectID:        row.ProjectID.String(),
		FromMode:         row.FromMode,
		ToMode:           row.ToMode,
		GitRemote:        row.GitRemote,
		DefaultBranch:    row.DefaultBranch,
		PreserveAs:       row.PreserveAs,
		State:            row.State,
		Step:             row.Step,
		ErrorCode:        row.ErrorCode,
		ErrorDetail:      row.ErrorDetail,
		LeaseOwner:       row.LeaseOwner,
		ReincarnateScope: row.ReincarnateScope,
		InitiatorID:      row.InitiatorID,
		CreatedAt:        row.CreatedAt.UTC(),
		UpdatedAt:        row.UpdatedAt.UTC(),
	}
	if row.LeaseExpiresAt != nil {
		t := row.LeaseExpiresAt.UTC()
		m.LeaseExpiresAt = &t
	}
	if row.CompletedAt != nil {
		t := row.CompletedAt.UTC()
		m.CompletedAt = &t
	}
	if row.Reincarnations != "" {
		var recs []store.WorkspaceMigrationReincarnation
		if err := json.Unmarshal([]byte(row.Reincarnations), &recs); err == nil {
			m.Reincarnations = recs
		}
	}
	return m
}

// checkNoActiveWorkspaceMigration verifies that projectUID holds no active
// workspace migration claim. Callers must invoke this inside a transaction
// after locking the project row (FOR UPDATE on Postgres) so a concurrent
// migration claim or commit cannot interleave with the guarded write.
func checkNoActiveWorkspaceMigration(ctx context.Context, client *ent.Client, projectUID uuid.UUID) error {
	exists, err := client.ProjectWorkspaceMigration.Query().
		Where(
			projectworkspacemigration.ProjectIDEQ(projectUID),
			projectworkspacemigration.StateIn(store.WorkspaceMigrationClaimStates()...),
		).
		Exist(ctx)
	if err != nil {
		return mapError(err)
	}
	if exists {
		return store.ErrWorkspaceMigrationInProgress
	}
	return nil
}

// checkProjectNotStaleAcrossWorkspaceMigration rejects a caller's project
// snapshot whose Updated timestamp predates the latest committed workspace
// migration on projectUID. Projects with no committed workspace migration
// are unaffected.
func checkProjectNotStaleAcrossWorkspaceMigration(ctx context.Context, client *ent.Client, projectUID uuid.UUID, snapshotUpdated time.Time) error {
	latest, err := client.ProjectWorkspaceMigration.Query().
		Where(
			projectworkspacemigration.ProjectIDEQ(projectUID),
			projectworkspacemigration.StateIn(
				store.WorkspaceMigrationStateCompleted,
				store.WorkspaceMigrationStateCompletedWithWarnings,
				store.WorkspaceMigrationStateReincarnating,
			),
			projectworkspacemigration.CompletedAtNotNil(),
		).
		Order(ent.Desc(projectworkspacemigration.FieldCompletedAt), ent.Desc(projectworkspacemigration.FieldID)).
		First(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil
		}
		return mapError(err)
	}
	if latest.CompletedAt == nil {
		return nil
	}
	completedAt := latest.CompletedAt.UTC().Truncate(time.Microsecond)
	if snapshotUpdated.IsZero() || completedAt.After(snapshotUpdated.UTC().Truncate(time.Microsecond)) {
		return fmt.Errorf("project snapshot predates workspace migration %s: %w", latest.ID, store.ErrVersionConflict)
	}
	return nil
}

// lockProjectRow acquires a row lock on the project row on Postgres (SQLite
// uses a single-writer pool). Returns store.ErrNotFound if the project does
// not exist.
func lockProjectRow(ctx context.Context, client *ent.Client, projectUID uuid.UUID) (*ent.Project, error) {
	q := client.Project.Query().Where(project.IDEQ(projectUID))
	if client.Driver().Dialect() == dialect.Postgres {
		q = q.ForUpdate()
	}
	row, err := q.Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return row, nil
}

// CreateProjectWorkspaceMigration inserts a new migration row. The partial
// unique index on (project_id) across claim-holding states enforces at most
// one active claim per project.
func (s *ProjectWorkspaceMigrationStore) CreateProjectWorkspaceMigration(ctx context.Context, m *store.ProjectWorkspaceMigration) error {
	if m == nil {
		return fmt.Errorf("%w: nil project workspace migration", store.ErrInvalidInput)
	}
	projUID, err := parseUUID(m.ProjectID)
	if err != nil {
		return fmt.Errorf("%w: invalid project ID %q", store.ErrInvalidInput, m.ProjectID)
	}
	var id uuid.UUID
	if m.ID != "" {
		id, err = parseUUID(m.ID)
		if err != nil {
			return fmt.Errorf("%w: invalid migration ID %q", store.ErrInvalidInput, m.ID)
		}
	} else {
		id = uuid.New()
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	createdAt := m.CreatedAt
	if createdAt.IsZero() {
		createdAt = now
	} else {
		createdAt = createdAt.UTC().Truncate(time.Microsecond)
	}
	updatedAt := m.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = createdAt
	} else {
		updatedAt = updatedAt.UTC().Truncate(time.Microsecond)
	}

	reincarnateScope := m.ReincarnateScope
	if reincarnateScope == "" {
		reincarnateScope = "none"
	}

	builder := s.client.ProjectWorkspaceMigration.Create().
		SetID(id).
		SetProjectID(projUID).
		SetFromMode(m.FromMode).
		SetToMode(m.ToMode).
		SetGitRemote(m.GitRemote).
		SetDefaultBranch(m.DefaultBranch).
		SetPreserveAs(m.PreserveAs).
		SetState(m.State).
		SetStep(m.Step).
		SetErrorCode(m.ErrorCode).
		SetErrorDetail(m.ErrorDetail).
		SetLeaseOwner(m.LeaseOwner).
		SetReincarnateScope(reincarnateScope).
		SetInitiatorID(m.InitiatorID).
		SetCreatedAt(createdAt).
		SetUpdatedAt(updatedAt)

	if m.LeaseExpiresAt != nil {
		t := m.LeaseExpiresAt.UTC().Truncate(time.Microsecond)
		builder.SetLeaseExpiresAt(t)
	}
	if m.CompletedAt != nil {
		t := m.CompletedAt.UTC().Truncate(time.Microsecond)
		builder.SetCompletedAt(t)
	}
	if len(m.Reincarnations) > 0 {
		builder.SetReincarnations(marshalRawJSON(m.Reincarnations))
	}

	row, err := builder.Save(ctx)
	if err != nil {
		if ent.IsConstraintError(err) {
			return store.ErrWorkspaceMigrationInProgress
		}
		return mapError(err)
	}
	m.ID = row.ID.String()
	m.CreatedAt = row.CreatedAt.UTC()
	m.UpdatedAt = row.UpdatedAt.UTC()
	return nil
}

// GetProjectWorkspaceMigration retrieves a migration row by ID.
func (s *ProjectWorkspaceMigrationStore) GetProjectWorkspaceMigration(ctx context.Context, id string) (*store.ProjectWorkspaceMigration, error) {
	uid, err := parseUUID(id)
	if err != nil {
		return nil, store.ErrNotFound
	}
	row, err := s.client.ProjectWorkspaceMigration.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	return workspaceMigrationFromEnt(row), nil
}

// GetLatestProjectWorkspaceMigration returns the most recently created
// migration row for projectID.
func (s *ProjectWorkspaceMigrationStore) GetLatestProjectWorkspaceMigration(ctx context.Context, projectID string) (*store.ProjectWorkspaceMigration, error) {
	projUID, err := parseUUID(projectID)
	if err != nil {
		return nil, store.ErrNotFound
	}
	row, err := s.client.ProjectWorkspaceMigration.Query().
		Where(projectworkspacemigration.ProjectIDEQ(projUID)).
		Order(ent.Desc(projectworkspacemigration.FieldCreatedAt), ent.Desc(projectworkspacemigration.FieldID)).
		First(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return workspaceMigrationFromEnt(row), nil
}

// GetActiveProjectWorkspaceMigration returns the currently claim-holding
// migration row for projectID, or store.ErrNotFound if none is active.
func (s *ProjectWorkspaceMigrationStore) GetActiveProjectWorkspaceMigration(ctx context.Context, projectID string) (*store.ProjectWorkspaceMigration, error) {
	projUID, err := parseUUID(projectID)
	if err != nil {
		return nil, store.ErrNotFound
	}
	row, err := s.client.ProjectWorkspaceMigration.Query().
		Where(
			projectworkspacemigration.ProjectIDEQ(projUID),
			projectworkspacemigration.StateIn(store.WorkspaceMigrationClaimStates()...),
		).
		First(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return workspaceMigrationFromEnt(row), nil
}

// UpdateProjectWorkspaceMigration persists mutable fields on an existing
// migration row.
func (s *ProjectWorkspaceMigrationStore) UpdateProjectWorkspaceMigration(ctx context.Context, m *store.ProjectWorkspaceMigration) error {
	if m == nil {
		return fmt.Errorf("%w: nil project workspace migration", store.ErrInvalidInput)
	}
	uid, err := parseUUID(m.ID)
	if err != nil {
		return fmt.Errorf("%w: invalid migration ID %q", store.ErrInvalidInput, m.ID)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	upd := s.client.ProjectWorkspaceMigration.UpdateOneID(uid).
		SetGitRemote(m.GitRemote).
		SetDefaultBranch(m.DefaultBranch).
		SetPreserveAs(m.PreserveAs).
		SetState(m.State).
		SetStep(m.Step).
		SetErrorCode(m.ErrorCode).
		SetErrorDetail(m.ErrorDetail).
		SetLeaseOwner(m.LeaseOwner).
		SetUpdatedAt(now)

	if m.ReincarnateScope != "" {
		upd.SetReincarnateScope(m.ReincarnateScope)
	}
	if m.LeaseExpiresAt != nil {
		t := m.LeaseExpiresAt.UTC().Truncate(time.Microsecond)
		upd.SetLeaseExpiresAt(t)
	} else {
		upd.ClearLeaseExpiresAt()
	}
	if m.CompletedAt != nil {
		t := m.CompletedAt.UTC().Truncate(time.Microsecond)
		upd.SetCompletedAt(t)
	} else {
		upd.ClearCompletedAt()
	}
	if len(m.Reincarnations) > 0 {
		upd.SetReincarnations(marshalRawJSON(m.Reincarnations))
	} else {
		upd.SetReincarnations("")
	}

	row, err := upd.Save(ctx)
	if err != nil {
		if ent.IsConstraintError(err) {
			return store.ErrWorkspaceMigrationInProgress
		}
		return mapError(err)
	}
	m.UpdatedAt = row.UpdatedAt.UTC()
	return nil
}

// UpdateOwnedProjectWorkspaceMigration atomically applies upd to migration id
// if and only if its current lease_owner matches expectedLeaseOwner. It never
// overwrites lease_expires_at unless upd.ClearLease is true.
func (s *ProjectWorkspaceMigrationStore) UpdateOwnedProjectWorkspaceMigration(ctx context.Context, id, expectedLeaseOwner string, upd store.WorkspaceMigrationStateUpdate) (bool, error) {
	uid, err := parseUUID(id)
	if err != nil {
		return false, fmt.Errorf("%w: invalid migration ID %q", store.ErrInvalidInput, id)
	}
	if expectedLeaseOwner == "" {
		return false, fmt.Errorf("%w: expectedLeaseOwner is required", store.ErrInvalidInput)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	q := s.client.ProjectWorkspaceMigration.Update().
		Where(
			projectworkspacemigration.IDEQ(uid),
			projectworkspacemigration.LeaseOwnerEQ(expectedLeaseOwner),
		).
		SetState(upd.State).
		SetStep(upd.Step).
		SetErrorCode(upd.ErrorCode).
		SetErrorDetail(upd.ErrorDetail).
		SetUpdatedAt(now)
	if upd.CompletedAt != nil {
		q.SetCompletedAt(upd.CompletedAt.UTC().Truncate(time.Microsecond))
	} else {
		q.ClearCompletedAt()
	}
	if upd.ClearLease {
		q.SetLeaseOwner("").ClearLeaseExpiresAt()
	}
	if upd.SetReincarnations {
		if len(upd.Reincarnations) > 0 {
			q.SetReincarnations(marshalRawJSON(upd.Reincarnations))
		} else {
			q.SetReincarnations("")
		}
	}
	n, err := q.Save(ctx)
	if err != nil {
		if ent.IsConstraintError(err) {
			return false, store.ErrWorkspaceMigrationInProgress
		}
		return false, mapError(err)
	}
	return n > 0, nil
}

// HasActiveProjectWorkspaceMigrations reports whether any migration row is in
// a resumable state (claimed, moving, committing, rolling_back).
func (s *ProjectWorkspaceMigrationStore) HasActiveProjectWorkspaceMigrations(ctx context.Context) (bool, error) {
	exists, err := s.client.ProjectWorkspaceMigration.Query().
		Where(projectworkspacemigration.StateIn(store.WorkspaceMigrationResumableStates()...)).
		Exist(ctx)
	if err != nil {
		return false, mapError(err)
	}
	return exists, nil
}

// ListExpiredProjectWorkspaceMigrations returns up to limit migration rows in
// resumable states whose lease_expires_at is nil or <= now, ordered
// oldest-first. When limit <= 0, a default batch size is applied.
func (s *ProjectWorkspaceMigrationStore) ListExpiredProjectWorkspaceMigrations(ctx context.Context, now time.Time, limit int) ([]*store.ProjectWorkspaceMigration, error) {
	cutoff := now.UTC().Truncate(time.Microsecond)
	rows, err := s.client.ProjectWorkspaceMigration.Query().
		Where(
			projectworkspacemigration.StateIn(store.WorkspaceMigrationResumableStates()...),
			projectworkspacemigration.Or(
				projectworkspacemigration.LeaseExpiresAtIsNil(),
				projectworkspacemigration.LeaseExpiresAtLTE(cutoff),
			),
		).
		Order(ent.Asc(projectworkspacemigration.FieldCreatedAt), ent.Asc(projectworkspacemigration.FieldID)).
		Limit(clampLimit(limit)).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]*store.ProjectWorkspaceMigration, 0, len(rows))
	for _, r := range rows {
		out = append(out, workspaceMigrationFromEnt(r))
	}
	return out, nil
}

// AcquireProjectWorkspaceMigrationLease atomically takes over the lease on
// migration id if it is in a resumable state and its lease is nil or expired
// (<= now).
func (s *ProjectWorkspaceMigrationStore) AcquireProjectWorkspaceMigrationLease(ctx context.Context, id, leaseOwner string, now, expiresAt time.Time) (*store.ProjectWorkspaceMigration, bool, error) {
	uid, err := parseUUID(id)
	if err != nil {
		return nil, false, fmt.Errorf("%w: invalid migration ID %q", store.ErrInvalidInput, id)
	}
	if leaseOwner == "" {
		return nil, false, fmt.Errorf("%w: leaseOwner is required", store.ErrInvalidInput)
	}
	cutoff := now.UTC().Truncate(time.Microsecond)
	exp := expiresAt.UTC().Truncate(time.Microsecond)

	n, err := s.client.ProjectWorkspaceMigration.Update().
		Where(
			projectworkspacemigration.IDEQ(uid),
			projectworkspacemigration.StateIn(store.WorkspaceMigrationResumableStates()...),
			projectworkspacemigration.Or(
				projectworkspacemigration.LeaseExpiresAtIsNil(),
				projectworkspacemigration.LeaseExpiresAtLTE(cutoff),
			),
		).
		SetLeaseOwner(leaseOwner).
		SetLeaseExpiresAt(exp).
		SetUpdatedAt(cutoff).
		Save(ctx)
	if err != nil {
		return nil, false, mapError(err)
	}
	if n == 0 {
		return nil, false, nil
	}
	row, err := s.client.ProjectWorkspaceMigration.Get(ctx, uid)
	if err != nil {
		return nil, false, mapError(err)
	}
	if row.LeaseOwner != leaseOwner {
		return nil, false, nil
	}
	return workspaceMigrationFromEnt(row), true, nil
}

// RenewProjectWorkspaceMigrationLease extends lease_expires_at if and only if
// id is in a lease-held state (resumable states plus reincarnating) and
// lease_owner matches.
func (s *ProjectWorkspaceMigrationStore) RenewProjectWorkspaceMigrationLease(ctx context.Context, id, leaseOwner string, expiresAt time.Time) (bool, error) {
	uid, err := parseUUID(id)
	if err != nil {
		return false, fmt.Errorf("%w: invalid migration ID %q", store.ErrInvalidInput, id)
	}
	if leaseOwner == "" {
		return false, fmt.Errorf("%w: leaseOwner is required", store.ErrInvalidInput)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	exp := expiresAt.UTC().Truncate(time.Microsecond)

	n, err := s.client.ProjectWorkspaceMigration.Update().
		Where(
			projectworkspacemigration.IDEQ(uid),
			projectworkspacemigration.LeaseOwnerEQ(leaseOwner),
			projectworkspacemigration.StateIn(store.WorkspaceMigrationLeaseHeldStates()...),
		).
		SetLeaseExpiresAt(exp).
		SetUpdatedAt(now).
		Save(ctx)
	if err != nil {
		return false, mapError(err)
	}
	return n > 0, nil
}

// TransitionNeedsAttentionWorkspaceMigration atomically transitions a
// migration row from needs_attention to toState.
func (s *ProjectWorkspaceMigrationStore) TransitionNeedsAttentionWorkspaceMigration(ctx context.Context, id, toState, leaseOwner string, leaseExpiresAt, completedAt *time.Time, errorCode, errorDetail string) (*store.ProjectWorkspaceMigration, bool, error) {
	uid, err := parseUUID(id)
	if err != nil {
		return nil, false, fmt.Errorf("%w: invalid migration ID %q", store.ErrInvalidInput, id)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	upd := s.client.ProjectWorkspaceMigration.Update().
		Where(
			projectworkspacemigration.IDEQ(uid),
			projectworkspacemigration.StateEQ(store.WorkspaceMigrationStateNeedsAttention),
		).
		SetState(toState).
		SetStep(toState).
		SetLeaseOwner(leaseOwner).
		SetErrorCode(errorCode).
		SetErrorDetail(errorDetail).
		SetUpdatedAt(now)
	if leaseExpiresAt != nil {
		upd.SetLeaseExpiresAt(leaseExpiresAt.UTC().Truncate(time.Microsecond))
	} else {
		upd.ClearLeaseExpiresAt()
	}
	if completedAt != nil {
		upd.SetCompletedAt(completedAt.UTC().Truncate(time.Microsecond))
	} else {
		upd.ClearCompletedAt()
	}
	n, err := upd.Save(ctx)
	if err != nil {
		return nil, false, mapError(err)
	}
	if n == 0 {
		return nil, false, nil
	}
	row, err := s.client.ProjectWorkspaceMigration.Get(ctx, uid)
	if err != nil {
		return nil, false, mapError(err)
	}
	if leaseOwner != "" && row.LeaseOwner != leaseOwner {
		return nil, false, nil
	}
	return workspaceMigrationFromEnt(row), true, nil
}

// CommitProjectWorkspaceMigration commits a workspace migration in a single
// row-locked transaction:
//  1. Locks the project row (FOR UPDATE on Postgres) and re-reads it.
//  2. Updates only git_remote, merges the migration-owned labels, and appends
//     AppendSharedDir to shared_dirs (if not already present).
//  3. Rewrites every non-deleted agent's applied_config (Workspace="",
//     GitClone=AgentGitClone, Branch=""), preserving all other applied_config
//     fields including NativeCloudRun.
//  4. Transitions the migration row to FinalState (releasing the claim).
func (s *ProjectWorkspaceMigrationStore) CommitProjectWorkspaceMigration(ctx context.Context, in store.WorkspaceMigrationCommitInput) (*store.Project, *store.ProjectWorkspaceMigration, error) {
	migUID, err := parseUUID(in.MigrationID)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: invalid migration ID %q", store.ErrInvalidInput, in.MigrationID)
	}
	projUID, err := parseUUID(in.ProjectID)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: invalid project ID %q", store.ErrInvalidInput, in.ProjectID)
	}
	finalState := in.FinalState
	if finalState == "" {
		finalState = store.WorkspaceMigrationStateCompleted
	}

	run := func(client *ent.Client) (*store.Project, *store.ProjectWorkspaceMigration, error) {
		// Lock all non-deleted agent rows in ascending ID order BEFORE locking
		// the project row, matching ProjectDeletionService.Delete's
		// LockProjectAgents -> DeleteProject lock order to prevent Postgres
		// deadlocks (40P01).
		agentQ := client.Agent.Query().
			Where(agent.ProjectIDEQ(projUID), agent.DeletedAtIsNil()).
			Order(ent.Asc(agent.FieldID))
		if client.Driver().Dialect() == dialect.Postgres {
			agentQ = agentQ.ForUpdate()
		}
		agents, err := agentQ.All(ctx)
		if err != nil {
			return nil, nil, mapError(err)
		}

		projRow, err := lockProjectRow(ctx, client, projUID)
		if err != nil {
			return nil, nil, err
		}

		// Lock the migration row (agents -> project -> project_workspace_migration)
		// so a concurrent AcquireProjectWorkspaceMigrationLease cannot race
		// between reading lease_owner and updating the row on Postgres.
		migQ := client.ProjectWorkspaceMigration.Query().Where(projectworkspacemigration.IDEQ(migUID))
		if client.Driver().Dialect() == dialect.Postgres {
			migQ = migQ.ForUpdate()
		}
		migRow, err := migQ.Only(ctx)
		if err != nil {
			return nil, nil, mapError(err)
		}
		if migRow.ProjectID != projUID {
			return nil, nil, fmt.Errorf("%w: migration does not belong to project", store.ErrInvalidInput)
		}
		if migRow.State != store.WorkspaceMigrationStateCommitting {
			return nil, nil, fmt.Errorf("%w: migration is in state %q, expected committing", store.ErrVersionConflict, migRow.State)
		}
		if in.LeaseOwner != "" && migRow.LeaseOwner != in.LeaseOwner {
			return nil, nil, fmt.Errorf("%w: migration lease owner is %q, expected %q", store.ErrVersionConflict, migRow.LeaseOwner, in.LeaseOwner)
		}

		// Merge only the migration-owned labels into the freshly read project labels.
		labels := maps.Clone(projRow.Labels)
		if labels == nil {
			labels = make(map[string]string, len(in.Labels))
		}
		for k, v := range in.Labels {
			labels[k] = v
		}

		// Append the preserved shared dir if not already declared.
		var sharedDirs []api.SharedDir
		if projRow.SharedDirs != "" {
			unmarshalRawJSON(projRow.SharedDirs, &sharedDirs)
		}
		hasDir := false
		for _, d := range sharedDirs {
			if d.Name == in.AppendSharedDir.Name {
				hasDir = true
				break
			}
		}
		if !hasDir && in.AppendSharedDir.Name != "" {
			sharedDirs = append(sharedDirs, in.AppendSharedDir)
		}

		// Ensure commit timestamp is strictly after projRow.Updated (at
		// microsecond precision) so any pre-migration snapshot is always
		// detected as stale by checkProjectNotStaleAcrossWorkspaceMigration.
		now := time.Now().UTC().Truncate(time.Microsecond)
		if in.CompletedAt != nil {
			t := in.CompletedAt.UTC().Truncate(time.Microsecond)
			if t.After(now) {
				now = t
			}
		}
		priorUpdated := projRow.Updated.UTC().Truncate(time.Microsecond)
		if !now.After(priorUpdated) {
			now = priorUpdated.Add(time.Microsecond)
		}

		updatedProjRow, err := client.Project.UpdateOneID(projUID).
			SetGitRemote(in.GitRemote).
			SetLabels(labels).
			SetSharedDirs(marshalRawJSON(sharedDirs)).
			SetUpdated(now).
			Save(ctx)
		if err != nil {
			return nil, nil, mapError(err)
		}

		// Rewrite applied_config for every non-deleted agent locked above.
		for _, a := range agents {
			var cfg *store.AgentAppliedConfig
			if a.AppliedConfig != "" {
				parsed, parseErr := parseAppliedConfig(a.AppliedConfig)
				if parseErr != nil {
					return nil, nil, fmt.Errorf("agent %s has corrupt applied_config: %w", a.ID, parseErr)
				}
				cfg = parsed
			}
			if cfg == nil {
				cfg = &store.AgentAppliedConfig{}
			}
			native := rowNativeCloudRun(a.AppliedConfig)
			cfg.Workspace = ""
			cfg.Branch = ""
			if in.AgentGitClone != nil {
				cloneCopy := *in.AgentGitClone
				if in.AgentGitClone.Depth != nil {
					d := *in.AgentGitClone.Depth
					cloneCopy.Depth = &d
				}
				if len(in.AgentGitClone.SparsePaths) > 0 {
					cloneCopy.SparsePaths = append([]string(nil), in.AgentGitClone.SparsePaths...)
				}
				cfg.GitClone = &cloneCopy
			} else {
				cfg.GitClone = nil
			}
			raw := marshalAppliedConfigNative(cfg, native)
			if err := client.Agent.UpdateOneID(a.ID).
				SetAppliedConfig(raw).
				AddStateVersion(1).
				SetUpdated(now).
				Exec(ctx); err != nil {
				return nil, nil, mapError(err)
			}
		}

		// Transition migration row to FinalState, releasing the claim atomically.
		// When continuing directly into post-commit "reincarnating", preserve
		// the worker's lease so batch reincarnation remains lease-fenced until
		// it settles; otherwise clear the lease.
		migUpd := client.ProjectWorkspaceMigration.UpdateOneID(migUID).
			SetState(finalState).
			SetStep(finalState).
			SetUpdatedAt(now)
		if finalState != store.WorkspaceMigrationStateReincarnating {
			migUpd.SetLeaseOwner("").ClearLeaseExpiresAt()
		}
		if in.ErrorCode != "" {
			migUpd.SetErrorCode(in.ErrorCode)
		}
		if in.ErrorDetail != "" {
			migUpd.SetErrorDetail(in.ErrorDetail)
		}
		if in.CompletedAt != nil || finalState == store.WorkspaceMigrationStateCompleted || finalState == store.WorkspaceMigrationStateCompletedWithWarnings || finalState == store.WorkspaceMigrationStateReincarnating {
			migUpd.SetCompletedAt(now)
		}
		updatedMigRow, err := migUpd.Save(ctx)
		if err != nil {
			return nil, nil, mapError(err)
		}

		return entProjectToStore(updatedProjRow), workspaceMigrationFromEnt(updatedMigRow), nil
	}

	if s.inTx {
		return run(s.client)
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, nil, mapError(err)
	}
	defer func() { _ = tx.Rollback() }()

	proj, mig, err := run(tx.Client())
	if err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, mapError(err)
	}
	return proj, mig, nil
}

// StartProjectWorkspaceMigrationReincarnation atomically transitions a
// committed migration (or an abandoned reincarnating migration whose lease has
// expired, or whose lease is nil and updated_at predates staleBefore) into the
// "reincarnating" state with a fresh worker lease via a single conditional
// UPDATE.
func (s *ProjectWorkspaceMigrationStore) StartProjectWorkspaceMigrationReincarnation(ctx context.Context, projectID, migrationID, scope string, now, staleBefore time.Time, leaseOwner string, leaseExpiresAt time.Time) (*store.ProjectWorkspaceMigration, error) {
	projUID, err := parseUUID(projectID)
	if err != nil {
		return nil, store.ErrNotFound
	}
	migUID, err := parseUUID(migrationID)
	if err != nil {
		return nil, store.ErrNotFound
	}
	if leaseOwner == "" {
		return nil, fmt.Errorf("%w: leaseOwner is required", store.ErrInvalidInput)
	}

	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC().Truncate(time.Microsecond)
	abandonedConds := []predicate.ProjectWorkspaceMigration{
		projectworkspacemigration.LeaseExpiresAtLTE(now),
	}
	if !staleBefore.IsZero() {
		cutoff := staleBefore.UTC().Truncate(time.Microsecond)
		abandonedConds = append(abandonedConds, projectworkspacemigration.And(
			projectworkspacemigration.LeaseExpiresAtIsNil(),
			projectworkspacemigration.UpdatedAtLT(cutoff),
		))
	}
	statePred := projectworkspacemigration.Or(
		projectworkspacemigration.StateIn(
			store.WorkspaceMigrationStateCompleted,
			store.WorkspaceMigrationStateCompletedWithWarnings,
		),
		projectworkspacemigration.And(
			projectworkspacemigration.StateEQ(store.WorkspaceMigrationStateReincarnating),
			projectworkspacemigration.Or(abandonedConds...),
		),
	)

	upd := s.client.ProjectWorkspaceMigration.Update().
		Where(
			projectworkspacemigration.IDEQ(migUID),
			projectworkspacemigration.ProjectIDEQ(projUID),
			statePred,
		).
		SetState(store.WorkspaceMigrationStateReincarnating).
		SetStep(store.WorkspaceMigrationStateReincarnating).
		SetReincarnateScope(scope).
		SetErrorCode("").
		SetErrorDetail("").
		SetLeaseOwner(leaseOwner).
		SetUpdatedAt(now)
	if !leaseExpiresAt.IsZero() {
		upd.SetLeaseExpiresAt(leaseExpiresAt.UTC().Truncate(time.Microsecond))
	} else {
		upd.ClearLeaseExpiresAt()
	}
	affected, err := upd.Save(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	if affected == 0 {
		row, getErr := s.client.ProjectWorkspaceMigration.Get(ctx, migUID)
		if getErr != nil {
			return nil, mapError(getErr)
		}
		if row.ProjectID != projUID {
			return nil, store.ErrNotFound
		}
		return nil, store.ErrVersionConflict
	}

	row, err := s.client.ProjectWorkspaceMigration.Get(ctx, migUID)
	if err != nil {
		return nil, mapError(err)
	}
	if leaseOwner != "" && row.LeaseOwner != leaseOwner {
		return nil, store.ErrVersionConflict
	}
	return workspaceMigrationFromEnt(row), nil
}
