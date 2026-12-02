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
	"errors"
	"fmt"
	"time"
)

// JiraProjectLink access levels (§3.3, §3.6.1).
const (
	JiraAccessLevelRead      = "read"
	JiraAccessLevelReadWrite = "read_write"
)

// JiraProjectLink status states (§3.3).
const (
	JiraLinkStateOK           = "ok"
	JiraLinkStateBindingLost  = "binding_lost"
	JiraLinkStateSiteMismatch = "site_mismatch"
	JiraLinkStateUnverified   = "unverified"
)

// Typed conflict errors for Jira project link and ASA deletion operations.
var (
	// ErrJiraServiceAccountInUse is returned when attempting to delete an
	// Atlassian service account that is still referenced by one or more
	// jira_project_links (ON DELETE RESTRICT).
	ErrJiraServiceAccountInUse = errors.New("jira service account is assigned to one or more projects")

	// ErrJiraProjectLinkExists is returned when creating a link for a Scion
	// project that already has one.
	ErrJiraProjectLinkExists = fmt.Errorf("%w: jira project link already exists", ErrAlreadyExists)

	// ErrJiraLinkServiceAccountChanged is returned when a binding insert or
	// proof-derived status write targets a link whose assigned
	// service_account_id changed since the proof ran. Wraps ErrVersionConflict
	// so API handlers map it to HTTP 409 (retryable).
	ErrJiraLinkServiceAccountChanged = fmt.Errorf("%w: jira project link service_account_id changed concurrently", ErrVersionConflict)
)

// JiraProjectLinkStatus records the latest verification/health state of a
// Scion project's Jira link (§3.3).
type JiraProjectLinkStatus struct {
	State     string            `json:"state"`
	CheckedAt *time.Time        `json:"checked_at,omitempty"`
	Bindings  map[string]string `json:"bindings,omitempty"` // jira_project_id -> last_error_code
}

// JiraProjectLink represents the Jira Cloud configuration of a single Scion
// project: its assigned pool ASA, access level, trigger opt-in, and status (§3.3).
type JiraProjectLink struct {
	ProjectID        string                `json:"project_id"`
	ServiceAccountID string                `json:"service_account_id"`
	AccessLevel      string                `json:"access_level"`
	TriggersEnabled  bool                  `json:"triggers_enabled"`
	Status           JiraProjectLinkStatus `json:"status"`
	CreatedBy        string                `json:"created_by,omitempty"`
	Created          time.Time             `json:"created"`
	Updated          time.Time             `json:"updated"`
}

// JiraProjectLinkStatusUpdate describes a status-only update guarded by a
// monotonic CheckedAt check and optional ExpectedServiceAccountID predicate.
type JiraProjectLinkStatusUpdate struct {
	Status    JiraProjectLinkStatus
	CheckedAt time.Time
	// ExpectedServiceAccountID, when non-empty, requires the link's currently
	// assigned service_account_id to match before applying the status write;
	// otherwise UpdateJiraProjectLinkStatus returns ErrJiraLinkServiceAccountChanged.
	ExpectedServiceAccountID string
}

// JiraProjectBinding represents one verified (Scion project, Jira project)
// binding under a JiraProjectLink (§3.3).
type JiraProjectBinding struct {
	ID             string    `json:"id"`
	ProjectID      string    `json:"project_id"`
	CloudID        string    `json:"cloud_id"`
	JiraProjectID  string    `json:"jira_project_id"`
	JiraProjectKey string    `json:"jira_project_key"`
	VerifiedAt     time.Time `json:"verified_at"`
	CreatedBy      string    `json:"created_by,omitempty"`
	Created        time.Time `json:"created"`
	// ExpectedServiceAccountID, when non-empty on CreateJiraProjectBinding,
	// locks the parent link row and returns ErrJiraLinkServiceAccountChanged
	// if the link's assigned service_account_id no longer matches the ASA that
	// produced the access proof. Not persisted or serialized.
	ExpectedServiceAccountID string `json:"-"`
}

// JiraProjectLinkMutationKind identifies the operation executed atomically by
// MutateJiraProjectLink under the jira_project_links row lock (FOR UPDATE on
// PostgreSQL; SQLite transaction serialization).
type JiraProjectLinkMutationKind string

const (
	// JiraLinkMutationBind inserts (or dedups) Binding, bumps link.Updated,
	// clears only Binding.JiraProjectID from the locked link's status.bindings,
	// and re-derives link.Status.State from the locked row (never clearing
	// site_mismatch).
	JiraLinkMutationBind JiraProjectLinkMutationKind = "bind"

	// JiraLinkMutationUnbind deletes JiraProjectID, bumps link.Updated, clears
	// only JiraProjectID from the locked link's status.bindings, and re-derives
	// link.Status.State from the locked row (never clearing site_mismatch).
	JiraLinkMutationUnbind JiraProjectLinkMutationKind = "unbind"

	// JiraLinkMutationVerify writes Status under the locked link row iff
	// ExpectedServiceAccountID, ExpectedBindingIDs, and monotonic CheckedAt
	// all match. Preserves link.Updated.
	JiraLinkMutationVerify JiraProjectLinkMutationKind = "verify"

	// JiraLinkMutationAssign locks the target ASA row then the link row,
	// validates ExpectedUpdated (OCC) and ExpectedBindingIDs (binding set),
	// updates ServiceAccountID/AccessLevel/Updated, and atomically writes
	// Status (when non-nil) in the same transaction.
	JiraLinkMutationAssign JiraProjectLinkMutationKind = "assign"
)

// JiraProjectLinkMutation describes an atomic, link-row-locked mutation
// executed by JiraProjectLinkStore.MutateJiraProjectLink.
type JiraProjectLinkMutation struct {
	Kind JiraProjectLinkMutationKind

	// ExpectedServiceAccountID, when non-empty, requires the locked link's
	// current service_account_id to match (else ErrJiraLinkServiceAccountChanged).
	ExpectedServiceAccountID string

	// CheckBindingSet, when true (used by Assign and Verify), requires the
	// locked link's current set of jira_project_id bindings to equal
	// ExpectedBindingIDs (including empty sets; else ErrVersionConflict).
	CheckBindingSet    bool
	ExpectedBindingIDs []string

	// Bind fields (JiraLinkMutationBind):
	Binding *JiraProjectBinding

	// Unbind fields (JiraLinkMutationUnbind):
	JiraProjectID string

	// Assign fields (JiraLinkMutationAssign):
	ServiceAccountID string
	AccessLevel      string
	ExpectedUpdated  time.Time

	// Status fields (JiraLinkMutationVerify and optional on JiraLinkMutationAssign):
	Status    *JiraProjectLinkStatus
	CheckedAt time.Time
}

// JiraProjectLinkMutationResult is returned by MutateJiraProjectLink.
type JiraProjectLinkMutationResult struct {
	Link    *JiraProjectLink
	Binding *JiraProjectBinding // populated for JiraLinkMutationBind
	Created bool                // populated for JiraLinkMutationBind
}

// JiraProjectLinkStore defines persistence operations for Jira project links,
// Jira project bindings, and transactional ASA/site-change coordination (§3.3).
type JiraProjectLinkStore interface {
	// CreateJiraProjectLink inserts a new Jira project link for a Scion project.
	// Returns ErrJiraProjectLinkExists if a link already exists for ProjectID,
	// or ErrNotFound if ProjectID or ServiceAccountID does not exist.
	CreateJiraProjectLink(ctx context.Context, link *JiraProjectLink) error

	// GetJiraProjectLink retrieves the Jira project link for projectID.
	// Returns ErrNotFound if absent.
	GetJiraProjectLink(ctx context.Context, projectID string) (*JiraProjectLink, error)

	// ListJiraProjectLinks returns all Jira project links ordered by project_id ascending.
	ListJiraProjectLinks(ctx context.Context) ([]JiraProjectLink, error)

	// ListJiraProjectLinksByASA returns all Jira project links assigned to
	// serviceAccountID, ordered by project_id ascending.
	ListJiraProjectLinksByASA(ctx context.Context, serviceAccountID string) ([]JiraProjectLink, error)

	// CountJiraProjectLinksByASA returns the number of Jira project links
	// referencing serviceAccountID.
	CountJiraProjectLinksByASA(ctx context.Context, serviceAccountID string) (int, error)

	// UpdateJiraProjectLink updates admin-owned assignment fields
	// (service_account_id, access_level) of an existing link using optimistic
	// concurrency on expectedUpdated (must match the stored Updated timestamp).
	// Status and triggers_enabled are not overwritten here. Returns ErrNotFound
	// if absent (or if the target ServiceAccountID does not exist), or
	// ErrVersionConflict if the row was modified concurrently.
	UpdateJiraProjectLink(ctx context.Context, link *JiraProjectLink, expectedUpdated time.Time) error

	// UpdateJiraProjectLinkWithStatus atomically updates admin-owned assignment
	// fields (service_account_id, access_level) with OCC on expectedUpdated AND
	// applies an optional statusUpdate in the same transaction so a reassignment
	// cannot commit without its re-proved status. Locks the target ASA row to
	// serialize against concurrent ASA deletion.
	UpdateJiraProjectLinkWithStatus(ctx context.Context, link *JiraProjectLink, expectedUpdated time.Time, statusUpdate *JiraProjectLinkStatusUpdate) error

	// UpdateJiraProjectLinkStatus applies a status-only update iff
	// update.CheckedAt is strictly newer than the stored status.checked_at (or
	// stored checked_at is nil). Returns applied=false, err=nil when skipped.
	// Preserves the row's Updated timestamp so background status writes do not
	// cause OCC conflicts with concurrent admin link edits. Returns ErrNotFound
	// if the link does not exist.
	UpdateJiraProjectLinkStatus(ctx context.Context, projectID string, update JiraProjectLinkStatusUpdate) (applied bool, err error)

	// DeleteJiraProjectLink deletes a project's Jira link (and its bindings via
	// ON DELETE CASCADE). The assigned ASA remains in the pool. Returns
	// ErrNotFound if absent.
	DeleteJiraProjectLink(ctx context.Context, projectID string) error

	// MarkAllJiraProjectLinksSiteMismatch sets every existing link's status
	// state to site_mismatch (with CheckedAt bumped past any existing checked_at
	// on each row) in a single transaction, preserving each row's Updated
	// timestamp. Returns the number of updated links.
	MarkAllJiraProjectLinksSiteMismatch(ctx context.Context, checkedAt time.Time) (int, error)

	// ForceDeleteJiraServiceAccount atomically deletes all links (and their
	// bindings via cascade) referencing serviceAccountID together with the ASA
	// row itself in one transaction. Returns the deleted links' project IDs
	// (sorted) or ErrNotFound if the ASA does not exist.
	ForceDeleteJiraServiceAccount(ctx context.Context, serviceAccountID string) ([]string, error)

	// CreateJiraProjectBinding inserts a verified (project_id, jira_project_id)
	// binding. If a binding for the same (project_id, jira_project_id) already
	// exists, the existing row is returned without error and created is false.
	// Returns ErrNotFound if no JiraProjectLink exists for binding.ProjectID.
	CreateJiraProjectBinding(ctx context.Context, binding *JiraProjectBinding) (result *JiraProjectBinding, created bool, err error)

	// GetJiraProjectBinding retrieves a binding by (projectID, jiraProjectID).
	// Returns ErrNotFound if absent.
	GetJiraProjectBinding(ctx context.Context, projectID, jiraProjectID string) (*JiraProjectBinding, error)

	// ListJiraProjectBindings returns all bindings for projectID, ordered by
	// jira_project_key ascending, then jira_project_id ascending.
	ListJiraProjectBindings(ctx context.Context, projectID string) ([]JiraProjectBinding, error)

	// ListAllJiraProjectBindings returns all bindings across all linked Scion
	// projects, ordered by project_id, jira_project_key, jira_project_id.
	ListAllJiraProjectBindings(ctx context.Context) ([]JiraProjectBinding, error)

	// DeleteJiraProjectBinding deletes the binding for (projectID, jiraProjectID).
	// Returns ErrNotFound if absent.
	DeleteJiraProjectBinding(ctx context.Context, projectID, jiraProjectID string) error

	// MutateJiraProjectLink executes a bind, unbind, verify, or assign mutation
	// atomically in one transaction holding the link row lock (FOR UPDATE on
	// PostgreSQL; SQLite tx serialization). Status is always derived from the
	// locked row's current state; binding insert/delete bumps link.Updated so
	// concurrent reassignments see binding-set changes.
	MutateJiraProjectLink(ctx context.Context, projectID string, op JiraProjectLinkMutation) (*JiraProjectLinkMutationResult, error)
}
