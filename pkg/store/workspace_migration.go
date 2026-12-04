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

// WorkspaceMigrationReincarnation records the outcome of one agent's
// post-commit reincarnation in a workspace migration.
type WorkspaceMigrationReincarnation struct {
	AgentID         string `json:"agentId"`
	ReincarnationID string `json:"reincarnationId,omitempty"`
	Outcome         string `json:"outcome"`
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
	CompletedAt     *time.Time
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

	// CommitProjectWorkspaceMigration atomically locks the project row,
	// re-reads it, updates only git_remote, the migration-owned labels, and
	// appends AppendSharedDir to shared_dirs; rewrites every non-deleted
	// agent's applied_config (Workspace="", GitClone=AgentGitClone, Branch="");
	// and transitions the migration row to FinalState (releasing the claim).
	CommitProjectWorkspaceMigration(ctx context.Context, in WorkspaceMigrationCommitInput) (*Project, *ProjectWorkspaceMigration, error)
}
