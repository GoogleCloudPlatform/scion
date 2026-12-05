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

// JiraProjectLink legacy stored status states.
//
// Under the per-row binding proof stamp model (§3.3, 2026-12-02), link and
// binding states (site_mismatch > reproof_required > proof_failed > ok, and
// no_bindings) are derived at read time from jira_project_bindings proof stamps
// and the persisted opsettings cloud_id via jiraapp.DeriveBindingState /
// jiraapp.DeriveLinkStatus. JiraLinkStateBindingLost and
// JiraProjectLinkStatus.Bindings are legacy/unused by current writers (the
// column is retained for additive schema compatibility); Phase A4 consumers
// must use the derived helpers rather than reading the stored status column.
const (
	JiraLinkStateOK          = "ok"
	JiraLinkStateBindingLost = "binding_lost" // legacy/unused by current writers
	JiraLinkStateUnverified  = "unverified"
)

// Typed conflict errors for Jira project link and ASA deletion operations.
var (
	// ErrJiraServiceAccountInUse is returned by DeleteJiraServiceAccount when
	// attempting to delete an Atlassian service account that is still
	// referenced by one or more jira_project_links (enforced under the ASA row
	// lock inside the delete transaction; the DB FK is ON DELETE CASCADE for
	// downgrade safety, §3.3).
	ErrJiraServiceAccountInUse = errors.New("jira service account is assigned to one or more projects")

	// ErrJiraProjectLinkExists is returned when creating a link for a Scion
	// project that already has one.
	ErrJiraProjectLinkExists = fmt.Errorf("%w: jira project link already exists", ErrAlreadyExists)

	// ErrJiraLinkServiceAccountChanged is returned when a binding insert or
	// proof-derived status write targets a link whose assigned
	// service_account_id changed since the proof ran. Wraps ErrVersionConflict
	// so API handlers map it to HTTP 409 (retryable).
	ErrJiraLinkServiceAccountChanged = fmt.Errorf("%w: jira project link service_account_id changed concurrently", ErrVersionConflict)

	// ErrJiraSiteChanged is returned when a bind commit observes that the
	// persisted Jira Cloud site cloud_id no longer matches the cloud_id the
	// access proof ran against. Wraps ErrVersionConflict (HTTP 409 site_changed).
	ErrJiraSiteChanged = fmt.Errorf("%w: jira site changed concurrently", ErrVersionConflict)

	// ErrJiraPreviousSiteBindingConflict is returned when Bind looks up an
	// existing (project_id, jira_project_id) row from a different Jira Cloud
	// site (cloud_id) whose jira_project_key does not match the newly proved
	// project's key (design §3.3, rev5-O2 option b).
	ErrJiraPreviousSiteBindingConflict = errors.New("jira project binding collides with a previous-site binding")

	// ErrJiraAccessLevelNotAllowed is returned by CreateJiraProjectLink and
	// MutateJiraProjectLink(Assign) when RequiredScope is set and the locked
	// target ASA row does not include that scope in granted_scopes (rev5-O4,
	// A3 sec L1).
	ErrJiraAccessLevelNotAllowed = errors.New("jira service account lacks required scope for requested access level")
)

// JiraPreviousSiteBindingConflictError carries the existing old-site binding
// details when a bind on the current site collides on numeric jira_project_id
// with a different Jira project key from a previous site (§3.3, rev5-O2).
type JiraPreviousSiteBindingConflictError struct {
	ExistingKey     string
	ExistingCloudID string
	JiraProjectID   string
	RequestedKey    string
}

func (e *JiraPreviousSiteBindingConflictError) Error() string {
	return fmt.Sprintf(
		"Jira project %s (id %s) collides with previous-site binding %s (cloud %s); unbind %s first, then bind %s",
		e.RequestedKey, e.JiraProjectID, e.ExistingKey, e.ExistingCloudID, e.ExistingKey, e.RequestedKey,
	)
}

func (e *JiraPreviousSiteBindingConflictError) Unwrap() error {
	return ErrJiraPreviousSiteBindingConflict
}

// JiraProjectLinkStatus holds the legacy JSON status column on
// jira_project_links (kept for additive schema compatibility) and is also used
// as the derived status carrier in read models. Current writers do not populate
// Bindings or write derived link states into the DB column; all runtime state
// is derived at read time from per-row jira_project_bindings proof stamps
// (verified_service_account_id, last_error_code, checked_at) and the persisted
// opsettings cloud_id (§3.3).
type JiraProjectLinkStatus struct {
	State     string            `json:"state"`
	CheckedAt *time.Time        `json:"checked_at,omitempty"`
	Bindings  map[string]string `json:"bindings,omitempty"` // legacy/unused by current writers; per-row LastErrorCode is authoritative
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

	// RequiredScope is an optional transient create-time guard (never persisted
	// or serialized): when non-empty on CreateJiraProjectLink, the store
	// re-checks that the FOR UPDATE-locked target ASA row's granted_scopes
	// contains RequiredScope, returning ErrJiraAccessLevelNotAllowed if missing
	// (A3 sec L1).
	RequiredScope string `json:"-"`
}

// JiraProjectBinding represents one (Scion project, Jira project) binding under
// a JiraProjectLink (§3.3). Binding proof is per row and stamped with both
// CloudID and VerifiedServiceAccountID; derived binding state
// (site_mismatch > reproof_required > proof_failed > ok) is computed at read
// time and never stored.
type JiraProjectBinding struct {
	ID                       string     `json:"id"`
	ProjectID                string     `json:"project_id"`
	CloudID                  string     `json:"cloud_id"`
	JiraProjectID            string     `json:"jira_project_id"`
	JiraProjectKey           string     `json:"jira_project_key"`
	VerifiedAt               time.Time  `json:"verified_at"`
	VerifiedServiceAccountID string     `json:"verified_service_account_id,omitempty"`
	LastErrorCode            string     `json:"last_error_code,omitempty"`
	CheckedAt                *time.Time `json:"checked_at,omitempty"`
	CreatedBy                string     `json:"created_by,omitempty"`
	Created                  time.Time  `json:"created"`
}

// JiraBindingProofResult records the outcome of proving one current-cloud
// binding against a specific (CloudID, ProofServiceAccountID) pair.
// MutateJiraProjectLink applies each result row-by-row only to rows matching
// (project_id, JiraProjectID) AND row.CloudID == CloudID, guarded by each
// row's monotonic CheckedAt.
type JiraBindingProofResult struct {
	JiraProjectID string
	CloudID       string
	// Succeeded is true when GET /rest/api/3/project/{id} succeeded (200).
	// On success, VerifiedServiceAccountID is stamped to the proving ASA,
	// VerifiedAt is updated, and LastErrorCode is cleared.
	// On failure, LastErrorCode is recorded and VerifiedServiceAccountID is
	// left untouched so a failed proof never stamps the failing ASA.
	Succeeded     bool
	LastErrorCode string
	// JiraProjectKey, when non-empty on a successful proof, refreshes the
	// denormalized Jira project key (e.g. Phase A4 health sweep key rename).
	JiraProjectKey string
}

// JiraProjectLinkMutationKind identifies the operation executed atomically by
// MutateJiraProjectLink under the jira_project_links row lock (FOR UPDATE on
// PostgreSQL; SQLite transaction serialization).
type JiraProjectLinkMutationKind string

const (
	// JiraLinkMutationBind inserts, updates in place (when an existing row for
	// (project_id, jira_project_id) carries a different cloud_id, different
	// verified_service_account_id, or non-empty last_error_code), or dedups
	// (same cloud_id + same ASA + no error) Binding. On insert/update, stamps
	// cloud_id, key, verified_service_account_id, verified_at, checked_at,
	// clears last_error_code, and bumps link.Updated.
	JiraLinkMutationBind JiraProjectLinkMutationKind = "bind"

	// JiraLinkMutationUnbind deletes JiraProjectID and bumps link.Updated.
	JiraLinkMutationUnbind JiraProjectLinkMutationKind = "unbind"

	// JiraLinkMutationVerify applies per-row BindingProofs under the locked
	// link row iff ExpectedServiceAccountID (when set), ExpectedBindingIDs
	// (when CheckBindingSet), and per-row monotonic CheckedAt all pass.
	// Preserves link.Updated. Phase A4's health sweep must use this kind.
	JiraLinkMutationVerify JiraProjectLinkMutationKind = "verify"

	// JiraLinkMutationAssign locks the target ASA row then the link row,
	// validates ExpectedUpdated (OCC) and ExpectedBindingIDs (when
	// CheckBindingSet), updates ServiceAccountID/AccessLevel/Updated, and
	// applies any current-cloud per-row BindingProofs in the same transaction.
	JiraLinkMutationAssign JiraProjectLinkMutationKind = "assign"

	// JiraLinkMutationSetTriggersEnabled toggles triggers_enabled on the locked
	// link row and bumps link.Updated.
	JiraLinkMutationSetTriggersEnabled JiraProjectLinkMutationKind = "set_triggers_enabled"
)

// JiraProjectLinkMutation describes an atomic, link-row-locked mutation
// executed by JiraProjectLinkStore.MutateJiraProjectLink.
type JiraProjectLinkMutation struct {
	Kind JiraProjectLinkMutationKind

	// ExpectedServiceAccountID, when non-empty, requires the locked link's
	// current service_account_id to match (else ErrJiraLinkServiceAccountChanged).
	ExpectedServiceAccountID string

	// ExpectedCloudID, when non-empty on JiraLinkMutationBind, compares the
	// proof's cloud_id against the persisted "jira" operational settings row
	// inside the transaction and returns ErrJiraSiteChanged on mismatch.
	// When no "jira" operational settings row exists (YAML mode), this check
	// is a no-op and the caller's in-memory site check is authoritative.
	ExpectedCloudID string

	// CheckBindingSet, when true, requires the locked link's current set of
	// jira_project_id bindings to equal ExpectedBindingIDs (including empty
	// sets; else ErrVersionConflict).
	CheckBindingSet    bool
	ExpectedBindingIDs []string

	// Bind fields (JiraLinkMutationBind):
	Binding *JiraProjectBinding

	// Unbind fields (JiraLinkMutationUnbind):
	JiraProjectID string

	// Assign fields (JiraLinkMutationAssign):
	ServiceAccountID string
	AccessLevel      string
	// RequiredScope, when non-empty on JiraLinkMutationAssign, is re-checked
	// against the FOR UPDATE-locked target ASA row's granted_scopes inside the
	// transaction (returning ErrJiraAccessLevelNotAllowed if missing, rev5-O4).
	RequiredScope   string
	ExpectedUpdated time.Time

	// Per-row proof fields (JiraLinkMutationVerify and optional on JiraLinkMutationAssign):
	// ProofServiceAccountID is the ASA that executed BindingProofs; defaults to
	// ServiceAccountID on Assign or ExpectedServiceAccountID on Verify.
	ProofServiceAccountID string
	BindingProofs         []JiraBindingProofResult
	CheckedAt             time.Time

	// SetTriggersEnabled field (JiraLinkMutationSetTriggersEnabled):
	TriggersEnabled bool
}

// JiraProjectLinkMutationResult is returned by MutateJiraProjectLink.
type JiraProjectLinkMutationResult struct {
	Link                    *JiraProjectLink
	Binding                 *JiraProjectBinding // populated for JiraLinkMutationBind
	Created                 bool                // true when Bind inserted a new binding row
	Updated                 bool                // true when Bind updated an existing old-cloud binding row in place
	PreviousTriggersEnabled bool                // populated for JiraLinkMutationSetTriggersEnabled from the locked row
}

// JiraProjectLinkStore defines persistence operations for Jira project links,
// Jira project bindings, and transactional ASA deletion coordination (§3.3).
//
// MutateJiraProjectLink is the single write path for all link assignment,
// binding, and proof-status mutations. Future writers (including Phase A4's
// health-sweep status writer) must route through MutateJiraProjectLink so the
// link row lock, ExpectedServiceAccountID, CheckBindingSet, and monotonic
// CheckedAt invariants are never bypassed.
type JiraProjectLinkStore interface {
	// CreateJiraProjectLink inserts a new Jira project link for a Scion project.
	// Returns ErrJiraProjectLinkExists if a link already exists for ProjectID,
	// ErrNotFound if ProjectID or ServiceAccountID does not exist, or
	// ErrJiraAccessLevelNotAllowed if link.RequiredScope is non-empty and the
	// locked target ASA row lacks that scope in granted_scopes.
	CreateJiraProjectLink(ctx context.Context, link *JiraProjectLink) error

	// GetJiraProjectLink retrieves the Jira project link for projectID.
	// Returns ErrNotFound if absent.
	GetJiraProjectLink(ctx context.Context, projectID string) (*JiraProjectLink, error)

	// ListJiraProjectLinks returns all Jira project links ordered by project_id ascending.
	ListJiraProjectLinks(ctx context.Context) ([]JiraProjectLink, error)

	// ListJiraProjectLinksByASA returns all Jira project links assigned to
	// serviceAccountID, ordered by project_id ascending.
	ListJiraProjectLinksByASA(ctx context.Context, serviceAccountID string) ([]JiraProjectLink, error)

	// DeleteJiraProjectLink deletes a project's Jira link (and its bindings via
	// ON DELETE CASCADE). The assigned ASA remains in the pool. Returns
	// ErrNotFound if absent.
	DeleteJiraProjectLink(ctx context.Context, projectID string) error

	// ForceDeleteJiraServiceAccount atomically deletes all links (and their
	// bindings via cascade) referencing serviceAccountID together with the ASA
	// row itself in one transaction. Returns the deleted links' project IDs
	// (sorted) or ErrNotFound if the ASA does not exist.
	ForceDeleteJiraServiceAccount(ctx context.Context, serviceAccountID string) ([]string, error)

	// GetJiraProjectBinding retrieves a binding by (projectID, jiraProjectID).
	// Returns ErrNotFound if absent.
	GetJiraProjectBinding(ctx context.Context, projectID, jiraProjectID string) (*JiraProjectBinding, error)

	// ListJiraProjectBindings returns all bindings for projectID, ordered by
	// jira_project_key ascending, then jira_project_id ascending.
	ListJiraProjectBindings(ctx context.Context, projectID string) ([]JiraProjectBinding, error)

	// ListAllJiraProjectBindings returns all bindings across all linked Scion
	// projects, ordered by project_id, jira_project_key, jira_project_id.
	ListAllJiraProjectBindings(ctx context.Context) ([]JiraProjectBinding, error)

	// ListJiraProjectBindingsForJiraProject returns all bindings matching
	// (cloudID, jiraProjectID), using the (cloud_id, jira_project_id) index,
	// ordered by project_id ascending.
	ListJiraProjectBindingsForJiraProject(ctx context.Context, cloudID, jiraProjectID string) ([]JiraProjectBinding, error)

	// ListJiraProjectBindingsByCloud returns all bindings for cloudID, ordered
	// by project_id, jira_project_key, jira_project_id ascending (used for
	// key-only webhook fallback resolution when issue.fields.project.id is absent).
	ListJiraProjectBindingsByCloud(ctx context.Context, cloudID string) ([]JiraProjectBinding, error)

	// MutateJiraProjectLink is the single locked write path for bind, unbind,
	// verify, and assign mutations on an existing Jira project link. Executes
	// atomically in one transaction holding the link row lock (FOR UPDATE on
	// PostgreSQL; SQLite tx serialization).
	//
	// Binding proof state is stamped per row on jira_project_bindings
	// (cloud_id, verified_service_account_id, last_error_code, checked_at);
	// link/binding health is derived at read time and never stored on
	// jira_project_links.status.
	//
	// Phase A4 note: the background health sweep MUST write per-row proof
	// results via MutateJiraProjectLink (Kind: JiraLinkMutationVerify) with
	// BindingProofs covering only current-cloud bindings. Each row is updated
	// only when its cloud_id matches the proof's CloudID and under its
	// per-row monotonic checked_at guard, leaving old-cloud rows untouched.
	MutateJiraProjectLink(ctx context.Context, projectID string, op JiraProjectLinkMutation) (*JiraProjectLinkMutationResult, error)
}
