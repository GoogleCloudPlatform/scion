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

package store

import (
	"context"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

// Workspace migration lifecycle states (ptone/scion#10857).
const (
	WorkspaceMigrationStateClaimed               = "claimed"
	WorkspaceMigrationStateMoving                = "moving"
	WorkspaceMigrationStateCommitting            = "committing"
	WorkspaceMigrationStateReincarnating         = "reincarnating"
	WorkspaceMigrationStateRollingBack           = "rolling_back"
	WorkspaceMigrationStateCompleted             = "completed"
	WorkspaceMigrationStateCompletedWithWarnings = "completed_with_warnings"
	WorkspaceMigrationStateFailed                = "failed"
	WorkspaceMigrationStateNeedsAttention        = "needs_attention"
)

// WorkspaceMigrationClaimStates returns the states that hold the project's
// migration claim (enforced by the partial unique index on
// project_workspace_migration.project_id). "reincarnating" runs after the
// claim is released and is intentionally excluded.
func WorkspaceMigrationClaimStates() []string {
	return []string{
		WorkspaceMigrationStateClaimed,
		WorkspaceMigrationStateMoving,
		WorkspaceMigrationStateCommitting,
		WorkspaceMigrationStateRollingBack,
		WorkspaceMigrationStateNeedsAttention,
	}
}

// IsWorkspaceMigrationClaimState reports whether state holds the project's
// migration claim.
func IsWorkspaceMigrationClaimState(state string) bool {
	switch state {
	case WorkspaceMigrationStateClaimed,
		WorkspaceMigrationStateMoving,
		WorkspaceMigrationStateCommitting,
		WorkspaceMigrationStateRollingBack,
		WorkspaceMigrationStateNeedsAttention:
		return true
	default:
		return false
	}
}

// WorkspaceMigrationReincarnation outcome values.
const (
	WorkspaceMigrationReincarnationOutcomePending   = "pending"
	WorkspaceMigrationReincarnationOutcomeCompleted = "completed"
	WorkspaceMigrationReincarnationOutcomeFailed    = "failed"
	WorkspaceMigrationReincarnationOutcomeSkipped   = "skipped"
)

// WorkspaceMigrationReincarnation records the outcome of one agent's
// post-commit reincarnation in a workspace migration.
type WorkspaceMigrationReincarnation struct {
	AgentID         string `json:"agentId"`
	ReincarnationID string `json:"reincarnationId,omitempty"`
	Outcome         string `json:"outcome"`
	Detail          string `json:"detail,omitempty"`
}

// ProjectWorkspaceMigration tracks one in-place workspace mode migration for a
// project.
type ProjectWorkspaceMigration struct {
	ID               string                            `json:"id"`
	ProjectID        string                            `json:"projectId"`
	FromMode         string                            `json:"fromMode"`
	ToMode           string                            `json:"toMode"`
	GitRemote        string                            `json:"gitRemote"`
	DefaultBranch    string                            `json:"defaultBranch"`
	PreserveAs       string                            `json:"preserveAs"`
	State            string                            `json:"state"`
	Step             string                            `json:"step,omitempty"`
	ErrorCode        string                            `json:"errorCode,omitempty"`
	ErrorDetail      string                            `json:"errorDetail,omitempty"`
	LeaseOwner       string                            `json:"leaseOwner,omitempty"`
	LeaseExpiresAt   *time.Time                        `json:"leaseExpiresAt,omitempty"`
	ReincarnateScope string                            `json:"reincarnateScope,omitempty"`
	Reincarnations   []WorkspaceMigrationReincarnation `json:"reincarnations,omitempty"`
	InitiatorID      string                            `json:"initiatorId,omitempty"`
	CreatedAt        time.Time                         `json:"createdAt"`
	UpdatedAt        time.Time                         `json:"updatedAt"`
	CompletedAt      *time.Time                        `json:"completedAt,omitempty"`

	// Computed dynamically on read for committed migrations; not persisted in DB.
	// StaleAgentCount is the number of running agents whose container started
	// before CompletedAt ("still on the old workspace").
	StaleAgentCount int      `json:"staleAgentCount"`
	StaleAgentIDs   []string `json:"staleAgentIds,omitempty"`
}

// WorkspaceMigrationResumableStates returns the active states whose worker
// holds a lease and that the reconciler may resume after lease expiry.
// "needs_attention" holds the project claim but waits for admin resolution and
// is intentionally excluded; "reincarnating" runs post-commit without a claim
// and is also excluded from reconciler pickup.
func WorkspaceMigrationResumableStates() []string {
	return []string{
		WorkspaceMigrationStateClaimed,
		WorkspaceMigrationStateMoving,
		WorkspaceMigrationStateCommitting,
		WorkspaceMigrationStateRollingBack,
	}
}

// WorkspaceMigrationLeaseHeldStates returns all states in which a worker holds
// an active lease that should be renewed by RenewProjectWorkspaceMigrationLease:
// the resumable pre-commit states plus post-commit "reincarnating".
func WorkspaceMigrationLeaseHeldStates() []string {
	states := WorkspaceMigrationResumableStates()
	return append(states, WorkspaceMigrationStateReincarnating)
}

// WorkspaceMigrationCommitInput carries the targeted updates applied in a
// single row-locked transaction when committing a workspace migration.
type WorkspaceMigrationCommitInput struct {
	MigrationID     string
	ProjectID       string
	GitRemote       string
	Labels          map[string]string
	AppendSharedDir api.SharedDir
	AgentGitClone   *api.GitCloneConfig
	FinalState      string
	ErrorCode       string
	ErrorDetail     string
	CompletedAt     *time.Time
	// LeaseOwner, when non-empty, requires the migration row's current
	// lease_owner to match before committing (fencing against stale workers).
	LeaseOwner string
}

// WorkspaceMigrationStateUpdate carries the fields mutated by a lease-holding
// worker during a fenced state transition. It never writes lease_expires_at
// from an in-memory snapshot; set ClearLease when leaving resumable states.
type WorkspaceMigrationStateUpdate struct {
	State             string
	Step              string
	ErrorCode         string
	ErrorDetail       string
	CompletedAt       *time.Time
	ClearLease        bool
	SetReincarnations bool
	Reincarnations    []WorkspaceMigrationReincarnation
}

// ProjectWorkspaceMigrationStore defines persistence operations for
// project_workspace_migration records and the atomic migration commit.
type ProjectWorkspaceMigrationStore interface {
	// CreateProjectWorkspaceMigration inserts a new migration row, acquiring
	// the project's migration claim via the partial unique index. Returns
	// ErrWorkspaceMigrationInProgress if another claim-holding row exists.
	CreateProjectWorkspaceMigration(ctx context.Context, m *ProjectWorkspaceMigration) error

	// GetProjectWorkspaceMigration retrieves a migration row by ID.
	GetProjectWorkspaceMigration(ctx context.Context, id string) (*ProjectWorkspaceMigration, error)

	// GetLatestProjectWorkspaceMigration returns the most recently created
	// migration row for projectID, or ErrNotFound if none exist.
	GetLatestProjectWorkspaceMigration(ctx context.Context, projectID string) (*ProjectWorkspaceMigration, error)

	// GetActiveProjectWorkspaceMigration returns the currently claim-holding
	// migration row for projectID, or ErrNotFound if none is active.
	GetActiveProjectWorkspaceMigration(ctx context.Context, projectID string) (*ProjectWorkspaceMigration, error)

	// UpdateProjectWorkspaceMigration persists state, step, error, lease,
	// reincarnations, and completed_at changes on an existing migration row.
	UpdateProjectWorkspaceMigration(ctx context.Context, m *ProjectWorkspaceMigration) error

	// UpdateOwnedProjectWorkspaceMigration atomically applies upd to migration
	// id if and only if its current lease_owner matches expectedLeaseOwner.
	// It preserves lease_expires_at in the DB unless upd.ClearLease is true.
	// Returns (true, nil) if updated, or (false, nil) if the lease was lost.
	UpdateOwnedProjectWorkspaceMigration(ctx context.Context, id, expectedLeaseOwner string, upd WorkspaceMigrationStateUpdate) (bool, error)

	// HasActiveProjectWorkspaceMigrations reports whether any migration row is
	// currently in a resumable state (claimed, moving, committing, rolling_back).
	HasActiveProjectWorkspaceMigrations(ctx context.Context) (bool, error)

	// ListExpiredProjectWorkspaceMigrations returns up to limit migration rows
	// in resumable states whose lease_expires_at is nil or <= now, ordered
	// oldest-first. When limit <= 0, a default batch size is applied.
	ListExpiredProjectWorkspaceMigrations(ctx context.Context, now time.Time, limit int) ([]*ProjectWorkspaceMigration, error)

	// AcquireProjectWorkspaceMigrationLease atomically takes over the lease on
	// migration id if it is in a resumable state and its lease is nil or
	// expired (<= now). Returns (row, true, nil) on success or (nil, false, nil)
	// if another replica holds a live lease or the row is no longer resumable.
	AcquireProjectWorkspaceMigrationLease(ctx context.Context, id, leaseOwner string, now, expiresAt time.Time) (*ProjectWorkspaceMigration, bool, error)

	// RenewProjectWorkspaceMigrationLease extends lease_expires_at if and only
	// if id is in a lease-held state (WorkspaceMigrationLeaseHeldStates) and
	// lease_owner matches. Returns false if the lease was lost or the migration
	// left lease-held states.
	RenewProjectWorkspaceMigrationLease(ctx context.Context, id, leaseOwner string, expiresAt time.Time) (bool, error)

	// TransitionNeedsAttentionWorkspaceMigration atomically transitions a
	// migration row from needs_attention to toState (rolling_back for retry, or
	// failed for abandon). Returns (row, true, nil) on success or
	// (nil, false, nil) if the row is no longer in needs_attention.
	TransitionNeedsAttentionWorkspaceMigration(ctx context.Context, id, toState, leaseOwner string, leaseExpiresAt, completedAt *time.Time, errorCode, errorDetail string) (*ProjectWorkspaceMigration, bool, error)

	// CommitProjectWorkspaceMigration atomically locks the project row,
	// re-reads it, updates only git_remote, the migration-owned labels, and
	// appends AppendSharedDir to shared_dirs; rewrites every non-deleted
	// agent's applied_config (Workspace="", GitClone=AgentGitClone, Branch="");
	// and transitions the migration row to FinalState (releasing the claim).
	CommitProjectWorkspaceMigration(ctx context.Context, in WorkspaceMigrationCommitInput) (*Project, *ProjectWorkspaceMigration, error)

	// StartProjectWorkspaceMigrationReincarnation atomically transitions
	// migrationID (belonging to projectID) into the "reincarnating" state with
	// a new worker lease (leaseOwner, leaseExpiresAt) when it is currently
	// "completed" or "completed_with_warnings", or when it is in "reincarnating"
	// with an expired lease (lease_expires_at <= now) or nil lease and
	// updated_at strictly before staleBefore (crash recovery for an abandoned
	// batch). Returns ErrNotFound if no matching migration exists for projectID,
	// or ErrVersionConflict if the CAS predicate did not match.
	StartProjectWorkspaceMigrationReincarnation(ctx context.Context, projectID, migrationID, scope string, now, staleBefore time.Time, leaseOwner string, leaseExpiresAt time.Time) (*ProjectWorkspaceMigration, error)
}
