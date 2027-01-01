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
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

// Common errors returned by store implementations.
var (
	ErrNotFound         = errors.New("not found")
	ErrNotSingular      = errors.New("not singular") // query matched more than one row
	ErrAlreadyExists    = errors.New("already exists")
	ErrVersionConflict  = errors.New("version conflict")
	ErrInvalidInput     = errors.New("invalid input")
	ErrRevisionConflict = errors.New("revision conflict")
	ErrQuotaExceeded    = errors.New("quota exceeded")

	// ErrMessageHoldCapReached is returned by HoldMessageAwaitingSession and
	// PrepareOrHoldMessage when an agent's held-message buffer is at its count cap.
	ErrMessageHoldCapReached = errors.New("agent message hold queue is full")

	// ErrMessageHoldAgeExceeded is returned by HoldMessageAwaitingSession and
	// PrepareOrHoldMessage when an agent's active held-message buffer has
	// exceeded its maximum age window.
	ErrMessageHoldAgeExceeded = errors.New("agent message hold queue has exceeded max age")

	// ErrDelegateReplyQueueFull is returned by EnqueueDelegateReply when the
	// delegate's pending reply queue has reached its configured depth cap.
	ErrDelegateReplyQueueFull = errors.New("delegate pending reply queue is full")

	// ErrInvalidCursor is returned for every pagination cursor a list call
	// cannot use: malformed, bound to another list, or naming no row. It
	// wraps ErrInvalidInput, so checks for that still match; the hub maps it
	// to 400 invalid_cursor (ptone/scion#3062).
	ErrInvalidCursor = fmt.Errorf("%w: invalid cursor", ErrInvalidInput)

	// ErrSystemOneAllowlistLimitExceeded is returned when a project's System One
	// instance allowlist would exceed MaxProjectSystemOneInstances entries. It
	// wraps ErrInvalidInput.
	ErrSystemOneAllowlistLimitExceeded = fmt.Errorf("%w: project System One instance allowlist exceeds maximum of %d entries", ErrInvalidInput, MaxProjectSystemOneInstances)

	// ErrSystemOneInstanceNotFound is returned when a project allowlist mutation
	// references a hub System One instance name that does not exist. It wraps
	// ErrNotFound.
	ErrSystemOneInstanceNotFound = fmt.Errorf("%w: system one instance not found", ErrNotFound)

	// ErrActiveReservationExists is returned by CreateUsageReservation when
	// the resource already holds an active (released_at IS NULL)
	// reservation for the same limit definition: the unique active
	// (limit_definition_id, resource_id) index refused the insert. It wraps
	// ErrAlreadyExists. A caller that loses this race reads the winner with
	// GetActiveReservation to tell a retry from a conflict.
	ErrActiveReservationExists = fmt.Errorf("%w: resource holds an active usage reservation for this limit", ErrAlreadyExists)

	// ErrTransferRaced is returned by TransferBrokerReservation when its
	// release matched no row although the row was read under lock.
	// Unreachable by construction; returned (after rollback) so the
	// contract fails closed. Retryable.
	ErrTransferRaced = errors.New("store: reservation transfer raced")

	// ErrInvalidTransfer is returned by TransferBrokerReservation for a
	// contradictory request (CreateIfAbsent together with
	// FromReservationID), before the transaction starts. The hub also wraps
	// it when it refuses a transfer to an empty broker ID.
	ErrInvalidTransfer = errors.New("store: invalid reservation transfer request")

	// ErrTransient marks a database conflict that a retry resolves: a
	// Postgres serialization failure or deadlock, or a busy or locked
	// SQLite database. The entadapter WithTx wraps such errors with it.
	ErrTransient = errors.New("transient database conflict")

	// ErrConversationProjectMismatch is returned when a write names a project
	// other than the one an existing conversation was created with, or names
	// a project for a group conversation created without one. A conversation
	// keeps the project it was created with; nothing is written.
	ErrConversationProjectMismatch = errors.New("conversation project cannot change")
	// ErrDeleteInProgress is returned by SetAgentRunID when a delete holds
	// the agent's row (see AgentStore.SetAgentRunID).
	ErrDeleteInProgress = errors.New("agent delete in progress")
	// ErrCredentialNotRecorded is returned by SetAgentRunID when the
	// agent credential it was given could not be recorded; nothing was
	// written.
	ErrCredentialNotRecorded = errors.New("agent credential not recorded")

	// ErrPhaseMismatch is returned by UpdateAgentStatus when
	// AgentStatusUpdate.IfPhase is set and the stored phase differs. It wraps
	// ErrVersionConflict, so callers and the HTTP error mapping treat it as a
	// conflict.
	ErrPhaseMismatch = fmt.Errorf("agent phase changed: %w", ErrVersionConflict)

	// ErrRunChanged is returned by UpdateAgentStatus when
	// AgentStatusUpdate.IfRunID is set and the stored run_id differs
	// (ptone/scion#2550): the row has moved to a newer run since the caller
	// dispatched its operation. It wraps ErrVersionConflict.
	ErrRunChanged = fmt.Errorf("agent run changed: %w", ErrVersionConflict)

	// ErrTemplateConflict is returned by UpdateTemplateContent when the
	// stored template no longer matches the caller's
	// TemplateContentPrecondition: another commit changed the template's
	// files since the caller read it (ptone/scion#4221). It wraps
	// ErrVersionConflict.
	ErrTemplateConflict = fmt.Errorf("template content changed: %w", ErrVersionConflict)

	// ErrHarnessConfigConflict is returned by UpdateHarnessConfigContent when
	// the stored harness-config no longer matches the caller's
	// HarnessConfigContentPrecondition: another commit changed its files
	// since the caller read it (ptone/scion#4219). It wraps
	// ErrVersionConflict.
	ErrHarnessConfigConflict = fmt.Errorf("harness config content changed: %w", ErrVersionConflict)

	// ErrShellAgentOwnerImmutable is returned by UpdateAgent when an attempt
	// is made to change or clear owner_id on an execution container (shell
	// harness; ptone/scion#8812 §3.4 S8). It wraps ErrInvalidInput.
	ErrShellAgentOwnerImmutable = fmt.Errorf("%w: execution container ownership cannot be changed", ErrInvalidInput)

	// ErrWorkspaceMigrationInProgress is returned when a project write, agent
	// start, or concurrent migration conflicts with an active workspace
	// migration claim on the project (ptone/scion#10857). It wraps
	// ErrVersionConflict so HTTP error mapping treats it as 409 Conflict.
	ErrWorkspaceMigrationInProgress = fmt.Errorf("workspace migration in progress: %w", ErrVersionConflict)

	// ErrSuperAdminBindingRestricted is returned when a non-reconciler caller
	// attempts to create a role binding for the super-admin role definition.
	// Super-admin authority is conferred exclusively via User.Role (out-of-band)
	// and the system reconciler; the F1.5 role-binding machinery must not be a
	// second grant path.
	ErrSuperAdminBindingRestricted = errors.New("super-admin role bindings can only be created by the system reconciler")

	// ErrDirectUserOnly is returned when a role binding for a direct-user-only
	// role (super-admin, project-owner) is attempted with a non-user principal.
	ErrDirectUserOnly = errors.New("this role requires a direct user principal")

	// ErrProjectMembersGroupPrincipal is returned when a role binding or a
	// child-group edge would name a project members group (see
	// IsProjectMembersGroup). Project members groups are system-managed and
	// cannot be granted roles or nested in another group. It wraps
	// ErrInvalidInput so generic mappers report it as a bad request.
	ErrProjectMembersGroupPrincipal = fmt.Errorf("%w: project members groups cannot be role-binding principals or child groups", ErrInvalidInput)

	// ErrScopeMismatch is returned when a role binding's scope type does not
	// match the role definition's scope type.
	ErrScopeMismatch = errors.New("binding scope type does not match role definition scope type")

	// ErrBuiltInMembershipConflict is returned when a principal already has
	// a built-in membership role in the same project. The caller must delete
	// the existing membership binding before assigning a different built-in
	// membership role (change-role = delete + create).
	ErrBuiltInMembershipConflict = errors.New("principal already has a built-in membership role in this project")

	// ErrIdentityKeyConflict is returned when writing an agent's identity
	// keys (its slug and/or slugify(displayName)) would collide with a key
	// already reserved by a different agent in the same project, including a
	// soft-deleted one. Kept distinct from ErrAlreadyExists so callers can
	// map it to a specific message instead of a generic conflict.
	ErrIdentityKeyConflict = errors.New("identity key already reserved by another agent in this project")

	// ErrInvalidPhase is returned by BeginLaunch when the agent's current
	// phase is not eligible for the requested launch kind (design
	// t1-async-create-v11.md §3.3): in P1a, a create launch requires phase
	// in {created, provisioning}. Callers must never fall back to a
	// synchronous send on this error (design §3.4, NB-1); it means a
	// concurrent write (e.g. a stop) landed first.
	ErrInvalidPhase = errors.New("agent phase is not eligible for this launch")

	// ErrScheduledExecOverlap is returned by CreateScheduledExecRun when a
	// recurring schedule already has an unfinished exec run whose DB lease
	// has not ended (ptone/scion#7884).
	ErrScheduledExecOverlap = errors.New("scheduled exec run overlap")

	// ErrScheduledExecEventClosed is returned by CreateScheduledExecRun when
	// the parent scheduled event is not in a claimed (fired or expired) state,
	// for example after unadmitted-event recovery or shutdown already marked
	// it failed (ptone/scion#8210).
	ErrScheduledExecEventClosed = errors.New("scheduled exec event is not open for admission")
)

// SystemReconcileCreatedBy is the CreatedBy sentinel that identifies the
// system reconciler as the caller of CreateRoleBinding. Only bindings
// with this CreatedBy value (or SystemBackfillCreatedBy) may target the
// super-admin role definition.
const SystemReconcileCreatedBy = "system-reconcile"

// SystemBackfillCreatedBy is the CreatedBy sentinel for the one-time
// startup backfill that migrates existing User.Role values into role bindings.
const SystemBackfillCreatedBy = "system-backfill"

// AdminAPICreatedBy is the CreatedBy sentinel that identifies super-admin
// role bindings created through the admin API (UI-granted promotions).
// These bindings are NOT touched by ReconcileSuperAdminBindings, making
// UI-promoted admins immune to AdminEmails config changes.
const AdminAPICreatedBy = "admin-api"

// SystemDefaultRoleCreatedBy is the legacy CreatedBy sentinel previously used
// for direct per-user system-scope custom default user role bindings. Custom
// default user roles are now bound directly to the hub-members group, and
// startup migration re-adds any users holding this sentinel binding to
// hub-members and deletes the sentinel binding.
const SystemDefaultRoleCreatedBy = "system-default-role"

// IsSuperAdminBindingAllowed reports whether the given CreatedBy value is
// permitted to create a super-admin role binding. Only the system reconciler,
// the startup backfill, and the admin API are allowed.
func IsSuperAdminBindingAllowed(createdBy string) bool {
	return createdBy == SystemReconcileCreatedBy || createdBy == SystemBackfillCreatedBy || createdBy == AdminAPICreatedBy
}

// IsSystemCreatedBinding reports whether the given CreatedBy value identifies
// a binding created automatically by the system (backfill, reconcile, or
// admin API). Used by cleanup routines to distinguish automatic bindings from
// administrator-created ones.
func IsSystemCreatedBinding(createdBy string) bool {
	return createdBy == SystemReconcileCreatedBy || createdBy == SystemBackfillCreatedBy || createdBy == AdminAPICreatedBy
}

// Store defines the interface for Hub data persistence.
// Implementations may use SQLite, PostgreSQL, Firestore, or other backends.
type Store interface {
	// Close releases any resources held by the store.
	Close() error

	// Ping checks connectivity to the underlying database.
	Ping(ctx context.Context) error

	// Migrate applies any pending database migrations.
	Migrate(ctx context.Context) error

	// WithTx executes fn inside a database transaction. All store operations
	// performed via the Store passed to fn participate in the same transaction.
	// If fn returns nil the transaction is committed; otherwise it is rolled
	// back and the error is returned to the caller. Nested calls are
	// pass-through (the inner callback receives the same transactional store).
	WithTx(ctx context.Context, fn func(tx Store) error) error

	// FinalizeAgentDeletion is the delete engine's terminal write (design
	// ptone/scion#2483 §2.3), as ONE transaction: it reads the agent
	// (row-locked where supported), evaluates pred, and when it holds
	// either applies set (DeletionFinalizeSoft, with UpdateAgentDeletion's
	// semantics, Derive included, except that soft mode alone also accepts
	// DeletionFields.SoftFinishRunID and SoftFinishPreviousRunIDs) or
	// removes the agent row and its cascade (DeletionFinalizeHard, as
	// DeleteAgent; a set carrying those run fields is refused with
	// ErrInvalidInput). Then, still inside the transaction and just before
	// commit, it calls hook (when non-nil) with a transaction-scoped Store,
	// the agent (the post-write row for soft, the pre-delete row for hard)
	// and the mode; a non-nil hook error rolls the whole finalize back and
	// is returned. Returns affected=0 with a nil
	// error when the predicate did not hold or the agent does not exist.
	// Must not be called from inside WithTx.
	FinalizeAgentDeletion(ctx context.Context, id string, pred DeletionPredicate, mode DeletionFinalizeMode, set DeletionFields, hook DeletionFinalizeHook) (affected int, err error)

	// PurgeDeletedAgents permanently removes soft-deleted agents older than
	// cutoff, together with the rows that reference them (group memberships,
	// identity keys), in one transaction. In the same transaction it
	// deactivates, with cause agent_hard_delete under one operation ID, the
	// active delegation edges whose delegate is a removed agent and the
	// removed agents' active service-account assignments. Returns the
	// number of agents purged. It is a Store method rather than an
	// AgentStore one because the cascade spans several sub-stores.
	PurgeDeletedAgents(ctx context.Context, cutoff time.Time) (int, error)

	// PurgeDeletedAgentsByID is PurgeDeletedAgents restricted to the agents
	// in ids: only those still soft-deleted before cutoff when the purge
	// runs are removed (a restore in between wins), with the same cascade.
	// Unknown or malformed IDs are skipped. Returns the number purged.
	PurgeDeletedAgentsByID(ctx context.Context, ids []string, cutoff time.Time) (int, error)

	// ListSoftDeletedAgentsBefore returns up to limit soft-deleted agents
	// with deleted_at before cutoff and an ID after afterID ("" for the
	// first page), in ascending ID order.
	ListSoftDeletedAgentsBefore(ctx context.Context, cutoff time.Time, afterID string, limit int) ([]*Agent, error)

	// CreateTestAdminUser creates an admin-kind test identity and its one
	// system role binding, in one transaction (the caller's, when called
	// inside WithTx). It is the only store path that writes
	// UserKindTestHubAdmin or UserKindTestSuperAdmin. It requires an admin
	// Kind, the kind's role (TestAdminRole), an email in the kind's domain
	// (TestAdminEmailDomain), a non-nil ExpiresAt, a non-empty IssuedBy and
	// IssuanceID, and a system-scoped roleDefinitionID, and refuses an empty
	// non-nil IssuerDelegationID (a non-empty one, from a workload issuer
	// delegation of the kind's scope, is written once); it returns
	// ErrInvalidInput otherwise. The binding is created with ExpiresAt equal
	// to the identity's expiry and CreatedBy TestIdentityIssuanceCreatedBy,
	// so it never outlives the identity. It is a Store method because it
	// spans the user and role-binding sub-stores.
	CreateTestAdminUser(ctx context.Context, user *User, roleDefinitionID string) (*RoleBinding, error)

	// CreateFederatedUser creates a federated account: a local user row
	// for a user of a trusted external issuer. It is the only store path
	// that writes UserKindFederated. It requires Kind UserKindFederated,
	// a non-empty HomeIssuer with a host and a FederatedEmail containing
	// "@", Status UserStatusPending or UserStatusActive, an empty Email
	// and an empty or viewer Role, and none of the test identity or
	// invite fields; it returns ErrInvalidInput otherwise. It generates
	// the ID when empty, normalizes HomeIssuer (NormalizeFederatedIssuer)
	// and FederatedEmail (NormalizeFederatedEmail), sets Role to viewer
	// and Email to FederatedSyntheticEmail, and writes them back to user.
	// A second account for the same (HomeIssuer, FederatedEmail) returns
	// ErrAlreadyExists.
	CreateFederatedUser(ctx context.Context, user *User) error

	// GetFederatedUserByEmail returns the federated account of
	// (homeIssuer, federatedEmail), both normalized before the lookup,
	// or ErrNotFound.
	GetFederatedUserByEmail(ctx context.Context, homeIssuer, federatedEmail string) (*User, error)

	// LinkFederatedIdentity records that the (issuer, subject) pair of
	// the trusted issuer is the federated account userID: an
	// ExternalIdentityBinding with Provider FederationIdentityProvider and
	// the lower-cased email. The account must be UserKindFederated with
	// HomeIssuer equal to the normalized issuer, and must not be linked
	// already (ErrInvalidInput otherwise); a pair linked to any account
	// returns ErrAlreadyExists, as does the later of two concurrent links
	// of one account. It does not change the account's status.
	LinkFederatedIdentity(ctx context.Context, userID, issuer, subject, email string) (*ExternalIdentityBinding, error)

	// GetFederatedUserBySubject resolves the (issuer, subject) pair of a
	// trusted issuer to its federated account through the binding
	// LinkFederatedIdentity wrote. It returns ErrNotFound when the pair
	// is not linked, or when the linked row is not UserKindFederated.
	GetFederatedUserBySubject(ctx context.Context, issuer, subject string) (*User, error)

	// LinkPendingFederatedUser is first contact for a pending federated
	// account: in one transaction it links (issuer, subject) to the
	// account userID, as LinkFederatedIdentity does, and sets the
	// account's status to UserStatusActive. The account must be
	// UserKindFederated, in UserStatusPending, not linked yet, with
	// HomeIssuer equal to the normalized issuer and FederatedEmail equal
	// to the normalized email (ErrInvalidInput otherwise). A pair already
	// linked to any account returns ErrAlreadyExists, as does the later
	// of two concurrent first contacts for one account, so a caller can
	// re-read with GetFederatedUserBySubject. It returns the updated
	// account. It is safe to call on the store passed to WithTx.
	LinkPendingFederatedUser(ctx context.Context, userID, issuer, subject, email string) (*User, error)

	// ListFederatedWorkloads returns a page of federated workload accounts
	// (UserKindFederated with a workload marker FederatedEmail), paired with
	// their linked federation subject, ordered by created_at ascending then ID
	// ascending. Pagination uses opts.Limit (default 50, max 200) and an opaque
	// keyset opts.Cursor; malformed cursors return ErrInvalidCursor (which wraps
	// ErrInvalidInput). TotalCount is populated unless opts.SkipTotalCount is true.
	ListFederatedWorkloads(ctx context.Context, opts ListOptions) (*ListResult[FederatedWorkload], error)

	// GetFederationSubjectsByUserIDs returns the linked federation subject
	// (Provider == FederationIdentityProvider) for each user ID in userIDs that
	// has one, using batched queries.
	GetFederationSubjectsByUserIDs(ctx context.Context, userIDs []string) (map[string]string, error)

	// CreateProjectVisitorRule creates a project visitor rule. It requires
	// a ProjectID, an Issuer (normalized with NormalizeFederatedIssuer) and
	// a Domain (normalized with NormalizeVisitorRuleDomain) that passes
	// ValidVisitorRuleDomain, and, when both bounds are set, an ExpiresAt
	// after NotBefore; it returns ErrInvalidInput otherwise. It generates
	// the ID when empty and writes the normalized fields, the ID and
	// CreatedAt back to rule. A second rule for the same (ProjectID,
	// Issuer, Domain) returns ErrAlreadyExists. It is safe to call on the
	// store passed to WithTx.
	CreateProjectVisitorRule(ctx context.Context, rule *ProjectVisitorRule) error

	// GetProjectVisitorRule returns the project visitor rule id, or
	// ErrNotFound.
	GetProjectVisitorRule(ctx context.Context, id string) (*ProjectVisitorRule, error)

	// ListProjectVisitorRules returns the project visitor rules of
	// projectID, oldest first.
	ListProjectVisitorRules(ctx context.Context, projectID string) ([]*ProjectVisitorRule, error)

	// ListActiveProjectVisitorRules returns the project visitor rules, of
	// every project, for issuer and domain (both normalized before the
	// lookup; the domain matches exactly) whose window contains at
	// (ProjectVisitorRule.ActiveAt), oldest first.
	ListActiveProjectVisitorRules(ctx context.Context, issuer, domain string, at time.Time) ([]*ProjectVisitorRule, error)

	// UpdateProjectVisitorRuleWindow replaces the NotBefore and
	// ExpiresAt of the project visitor rule id (nil clears a bound)
	// and of every role binding the rule created (SourceRuleID), in
	// one transaction, and returns the updated rule and the updated
	// bindings. The project row (as LockProjectForMembership does)
	// and then the rule row are locked before the bindings are
	// changed, so a rule binding created concurrently either
	// is changed too or takes the new window, and a concurrent
	// deletion of the project runs before or after it. A missing
	// rule returns ErrNotFound. It is safe to call on the store
	// passed to WithTx.
	UpdateProjectVisitorRuleWindow(ctx context.Context, id string, notBefore, expiresAt *time.Time) (*ProjectVisitorRule, []*RoleBinding, error)

	// DeleteProjectVisitorRule deletes the project visitor rule id, every
	// role binding it created (SourceRuleID) and its exclusions, in one
	// transaction, and returns the deleted bindings. A binding with no
	// SourceRuleID (a visitor grant by email) is never deleted. The
	// project row (as LockProjectForMembership does) and then the rule row
	// are locked before the bindings are deleted, so a rule binding
	// created concurrently is either deleted too or refused, and a
	// concurrent deletion of the project runs before or after it. A missing
	// rule returns ErrNotFound. It is safe to call on the store passed to
	// WithTx.
	DeleteProjectVisitorRule(ctx context.Context, id string) ([]*RoleBinding, error)

	// DeleteProjectVisitorRulesByProject deletes every project visitor
	// rule of projectID, every role binding they created (SourceRuleID)
	// and their exclusions, in one transaction, and returns the number of
	// rules deleted. Project deletion calls it, so no rule of a deleted
	// project binds anyone afterwards. It is safe to call on the store
	// passed to WithTx.
	DeleteProjectVisitorRulesByProject(ctx context.Context, projectID string) (int, error)

	// DeleteInactiveVisitorGrant deletes the project-visitor binding
	// bindingID when it is a visitor grant by email (no SourceRuleID) whose
	// window does not contain at (expired, or not started yet), and
	// reports whether it deleted it. Any other binding, an active grant
	// and a missing binding are left alone and return false. The binding
	// is read and checked in the same transaction as the delete. It is
	// safe to call on the store passed to WithTx.
	DeleteInactiveVisitorGrant(ctx context.Context, bindingID string, at time.Time) (bool, error)

	// CreateProjectVisitorExclusion records that the project visitor rule
	// ruleID no longer binds the user userID, so the rule does not create
	// that binding again. Recording an existing exclusion is not an error.
	// A missing rule returns ErrNotFound. It is safe to call on the store
	// passed to WithTx.
	CreateProjectVisitorExclusion(ctx context.Context, ruleID, userID, createdBy string) error

	// IsProjectVisitorExcluded reports whether the project visitor rule
	// ruleID has an exclusion for the user userID.
	IsProjectVisitorExcluded(ctx context.Context, ruleID, userID string) (bool, error)

	// ListFixtureRootedResources returns the agents (soft-deleted ones
	// included), schedules, groups and projects whose creation-time
	// provenance stamp has fixture_root_id == rootID (ptone/scion#4240,
	// Phase 3b). Only the stamp selects: a row with no stamp, or another
	// root, is never returned, whatever its owner or creator. At most
	// limit rows of each kind are returned (limit <= 0: no limit), and
	// Truncated reports whether any kind had more.
	ListFixtureRootedResources(ctx context.Context, rootID string, limit int) (*FixtureRootedResources, error)

	// ListFixtureRoots returns the distinct creation-time provenance stamps
	// (fixture_root_id, fixture_issuer_id) carried by agents (soft-deleted
	// ones included), schedules, groups and projects (ptone/scion#4240,
	// Phase 3c), ordered by root ID. A non-empty issuerID keeps only the
	// stamps whose fixture_issuer_id is issuerID; an empty one keeps every
	// stamp. A non-empty afterRootID is a cursor: only roots ordered after
	// it are returned. Only the stamp columns select: an unstamped row is
	// never counted. At most limit stamps are returned (limit <= 0: no
	// limit), and more reports whether further roots follow the page.
	ListFixtureRoots(ctx context.Context, issuerID, afterRootID string, limit int) (roots []FixtureProvenance, more bool, err error)

	// ListIssuanceStampedGrants returns the grant rows whose issuance_id is
	// issuanceID (ptone/scion#4240, admin tier A3 grant shaping): role
	// bindings, group memberships, role definitions, invite codes and
	// broker join tokens, in that order, each kind by ID. Only the stamp
	// selects. At most limit rows of each kind are returned (limit <= 0:
	// no limit); truncated reports whether any kind had more. An empty
	// issuanceID returns ErrInvalidInput.
	ListIssuanceStampedGrants(ctx context.Context, issuanceID string, limit int) (grants []IssuanceStampedGrant, truncated bool, err error)

	// DeleteIssuanceStampedGrant deletes the row g names when it still
	// carries issuanceID, and reports whether it deleted it (false: gone,
	// or no longer that issuance's row, for example a join token minted
	// again since). A role definition still referenced by any role
	// binding is not deleted: ErrStampedRoleInUse.
	DeleteIssuanceStampedGrant(ctx context.Context, g IssuanceStampedGrant, issuanceID string) (bool, error)

	// Agent operations
	AgentStore

	// Project operations
	ProjectStore

	// RuntimeBroker operations
	RuntimeBrokerStore

	// BrokerDispatch operations (multi-node command dispatch)
	BrokerDispatchStore

	// Hold-until-session re-drive operations (ptone/scion#7881)
	MessageHoldStore

	// Template operations
	TemplateStore

	// HarnessConfig operations
	HarnessConfigStore

	// User operations
	UserStore

	// UserTerminalWorkspace operations
	UserTerminalWorkspaceStore

	// UserExecContainer operations (ptone/scion#8817)
	UserExecContainerStore

	// MCPAuthAttempt operations (ptone/scion#10066)
	MCPAuthAttemptStore

	// ProjectProvider operations
	ProjectProviderStore

	// EnvVar operations
	EnvVarStore

	// Secret operations
	SecretStore

	// Pending (agent-written, awaiting owner approval) user secrets
	PendingSecretStore

	// Secret encryption policy and migration records
	SecretEncryptionStore

	// Group operations (Hub Permissions System)
	GroupStore

	// User Access Token operations
	UserAccessTokenStore

	// MCP OAuth 2.1 Authorization Server operations
	MCPOAuthStore

	// SCIM 2.0 bearer token operations
	SCIMTokenStore

	// Forced user deletion tombstones (ptone/scion#2143)
	UserDeletionStore

	// Broker Secret operations (Runtime Broker authentication)
	BrokerSecretStore

	// Notification operations (Agent Status Notification System)
	NotificationStore

	// ScheduledEvent operations (One-Shot Timers)
	ScheduledEventStore

	// Schedule operations (Recurring Schedules)
	ScheduleStore

	// Scheduled exec run operations (ptone/scion#7883)
	ScheduledExecRunStore

	// Trigger and webhook endpoint operations (ptone/scion#7961)
	TriggerStore

	// GCP Service Account operations (GCP Identity for Agents)
	GCPServiceAccountStore

	// GitHub App Installation operations
	GitHubInstallationStore

	// Jira Atlassian Service Account pool operations (ptone/scion#10054)
	JiraServiceAccountStore

	// Jira project link and binding operations (ptone/scion#10054, Phase A3)
	JiraProjectLinkStore

	// Message operations (Bidirectional Human-Agent Messaging)
	MessageStore

	// Maintenance operations (Admin Maintenance Panel)
	MaintenanceStore

	// Project Sync State operations (Workspace Sync Metadata)
	ProjectSyncStateStore

	// Allow List operations (User Access Control)
	AllowListStore

	// Invite Code operations (User Invitation System)
	InviteCodeStore

	// LifecycleHook operations (Configurable Agent Lifecycle Hooks)
	LifecycleHookStore

	// Skill operations (Skill Bank)
	SkillStore

	// Skill Registry operations (Hub-to-Hub Federation)
	SkillRegistryStore

	// HubSetting operations (Two-Tier Settings Architecture)
	HubSettingStore

	// BrokerSetting operations (ptone/scion#2061 P2, ptone/scion#2177)
	BrokerSettingStore

	// SkillInjection operations (Injected-Skills List)
	SkillInjectionStore

	// ProjectPreStartHook operations (Project-Level Pre-Start Customization Scripts)
	ProjectPreStartHookStore

	// AgentSessionMetrics operations (Hub Metrics Reporting)
	AgentSessionMetricsStore

	// Conversation operations (Multi-Party Messaging)
	ConversationStore

	// Thread group operations (project-scoped chat thread groups,
	// ptone/scion#4424)
	ThreadGroupStore

	// Role operations (Permissions Foundation Phase 1E)
	RoleStore

	// Delegation Edge operations (Permissions Foundation Phase 1G)
	DelegationEdgeStore
	AgentServiceAccountAssignmentStore

	// Delegation-provenance adoption records
	DelegationAdoptionStore

	// Agent Hold operations
	AgentHoldStore

	// Membership Loss Check operations
	MembershipLossCheckStore

	// Agent Credential operations (Permissions Foundation Phase 1H)
	AgentCredentialStore

	// Agent delegation grant and delegated credential operations
	AgentDelegationStore

	// Agent Identity Key operations (per-project display-name / slug uniqueness)
	AgentIdentityKeyStore

	// Agent Avatar operations (stable per-agent avatar assignments)
	AgentAvatarStore

	// Avatar Pack operations (installed portable family packs & template portraits)
	AvatarPackStore

	// Mutation Audit operations (Authorization Mutation Audit Phase 1I)
	MutationAuditStore

	// Quota operations (Permissions Phase 2B — Limits/Quotas)
	QuotaStore

	// Access Constraint operations (AC1 — Operator Access Constraint Backend)
	AccessConstraintStore

	// External Identity operations (GE Google Credential Exchange & Multi-Identity)
	ExternalIdentityStore

	// Identity link challenge operations (multi-identity OAuth linking & merge verification)
	IdentityLinkChallengeStore

	// Duplicate-user merge operations (ptone/scion#12661)
	UserMergeStore

	// Agent Reincarnation operations (agent-reincarnate, ptone/scion#1821)
	AgentReincarnationStore

	// Hub-instance registry operations (health dashboard F3)
	HubInstanceStore

	// Workload-bound issuer delegations (test identities, ptone/scion#4240)
	TestIdentityDelegationStore

	// Decision prompt decisions and answers (ptone/scion#7514)
	DecisionStore

	// Agent-to-human secret requests (ptone/scion#8747)
	SecretRequestStore

	// Human-approved command requests and runs (ptone/scion#9278)
	CommandRequestStore

	// System One provider instances (ptone/scion#8044)
	SystemOneInstanceStore

	// Project-scoped message admission policies and decisions (ptone/scion#8047)
	MessagePolicyStore

	// Consumer-neutral agent rule proposals (ptone/scion#10464)
	RuleProposalStore

	// Project-level chat trigger source switch (ptone/scion#12066 Rev 4)
	ChatTriggerProjectSourceStore

	// Tokenomics Track 1 operational usage ledger (ptone/scion#9233)
	UsageLedgerStore

	// Tokenomics Hub pricing overrides and aliases (ptone/scion#9266)
	PricingConfigStore

	// Tokenomics Track 2 raw trajectory segments (ptone/scion#9250)
	TrajectorySegmentStore

	// Tokenomics Track 2 broker harvest outcome records (ptone/scion#9253)
	TrajectoryHarvestStore

	// Pre-suspend terminal screen snapshots (ptone/scion#8530)
	AgentSuspendScreenStore

	// Resumable chunked web upload sessions (ptone/scion#8654)
	UploadSessionStore

	// Per-project Git SSH key metadata and pinned known_hosts (ptone/scion#1421)
	ProjectGitSSHKeyStore

	// Scion Applications snapshots and per-project bindings (ptone/scion#11027)
	AppSnapshotStore
	ProjectAppBindingStore

	// In-place project workspace mode migrations (ptone/scion#10857)
	ProjectWorkspaceMigrationStore

	// Personal live-agent delegates and containerless pending reply queue (ptone/scion#12181)
	PersonalDelegateStore

	// Project Desktops and participants (ptone/scion#12795)
	DesktopStore
}

// StallCutoffs holds the activity-age cutoffs used by MarkStalledAgents.
// Running agents eligible for stall detection use Activity, except activity
// "thinking", which uses Thinking so slow model calls are not prematurely
// marked stalled.
type StallCutoffs struct {
	Activity time.Time // now - StalledThreshold: every included activity except thinking
	Thinking time.Time // now - effectiveThinkingThreshold
}

// AgentStore defines agent-related persistence operations.
type AgentStore interface {
	// CreateAgent creates a new agent record.
	// Returns ErrAlreadyExists if an agent with the same ID exists.
	CreateAgent(ctx context.Context, agent *Agent) error

	// CreateAgentWithQuotaOrigin atomically validates the locked parent creator
	// row and its run attribution, creates the child agent record, and inserts
	// the immutable quota_agent_origins row in a single transaction.
	// Returns ErrInvalidParentOrigin for malformed input and ErrStaleParentRun
	// when the parent row, active run, credential binding, or run attribution
	// does not match.
	CreateAgentWithQuotaOrigin(ctx context.Context, agent *Agent, originReq *AgentQuotaOriginRequest) error

	// GetAgentQuotaOrigin returns the immutable quota_agent_origins row for
	// childAgentID, or ErrNotFound when no origin row exists (distinguishing a
	// user-created root agent from an agent-spawned child whose principal-less
	// parent bound an explicit NULL InheritedUserID).
	GetAgentQuotaOrigin(ctx context.Context, childAgentID string) (*AgentQuotaOrigin, error)

	// GetAgent retrieves an agent by ID.
	// Returns ErrNotFound if the agent doesn't exist.
	GetAgent(ctx context.Context, id string) (*Agent, error)

	// GetAgentRunState reads only the run_id and deleted_at of an agent,
	// by ID. Like GetAgent it returns a soft-deleted row (DeletedAt set),
	// and ErrNotFound for a missing row or a malformed ID.
	GetAgentRunState(ctx context.Context, id string) (AgentRunState, error)

	// GetAgentBySlug retrieves an agent by its slug within a project.
	// Returns ErrNotFound if the agent doesn't exist.
	GetAgentBySlug(ctx context.Context, projectID, slug string) (*Agent, error)

	// GetAgentsByIDs retrieves agents by a list of IDs.
	// Returns only agents that exist; missing IDs are silently skipped.
	// The returned map is keyed by agent ID.
	GetAgentsByIDs(ctx context.Context, ids []string) (map[string]*Agent, error)

	// GetAgentsByIDsIncludingDeleted is GetAgentsByIDs without the
	// soft-delete filter: like GetAgent, it also returns agents whose
	// DeletedAt is set. Missing or malformed IDs are silently skipped.
	GetAgentsByIDsIncludingDeleted(ctx context.Context, ids []string) (map[string]*Agent, error)

	// UpdateAgent updates an existing non-deleted agent's config, identity,
	// metadata, and reincarnation fields using optimistic locking via StateVersion.
	// Returns ErrVersionConflict if the version doesn't match (including when
	// a concurrent soft delete bumped StateVersion).
	// Returns ErrNotFound if the agent doesn't exist, or if StateVersion
	// matches on a soft-deleted row.
	// It never writes runtime status columns (phase, activity, tool_name,
	// connection_state, container_status, runtime_state, stalled_from_activity,
	// exit_code, exit_reason, message, last_activity_event, activity_since;
	// see UpdateAgentStatus), launch_* columns, soft_delete_op_id (see
	// SetAgentSoftDeleteOpID), deleted_at (see UpdateAgentDeletion /
	// FinalizeAgentDeletion / RestoreAgent), or last_seen (see CreateAgent /
	// UpdateAgentStatus).
	UpdateAgent(ctx context.Context, agent *Agent) error

	// RestoreAgent clears deleted_at on a soft-deleted agent, compare-and-set
	// on expectedVersion, and bumps state_version. It is the only post-create
	// path that clears deleted_at. Returns the new state version; ErrNotFound
	// if the agent does not exist or is not soft-deleted; ErrVersionConflict
	// if the version does not match.
	RestoreAgent(ctx context.Context, id string, expectedVersion int64) (int64, error)

	// UpdateAgentConfig writes only the agent's applied config (and its
	// harness_config shadow) and pending config, compare-and-set on
	// expectedVersion, and bumps state_version. A nil pending clears the
	// pending config. It leaves every status, phase and lifecycle column as
	// it is, so a start path that has moved the row on (the starting phase,
	// a start claim) can persist a config change from its own copy of the
	// agent without writing that copy's stale status back. Returns the new
	// state version; ErrNotFound if the agent doesn't exist or is
	// soft-deleted; ErrVersionConflict if the version doesn't match.
	UpdateAgentConfig(ctx context.Context, agentID string, expectedVersion int64, applied *AgentAppliedConfig, pending *AgentPendingConfig) (int64, error)

	// UpdateAgentAppliedConfigMaintenance writes only the agent's applied
	// config (and its harness_config shadow) for maintenance migrations,
	// compare-and-set on expectedVersion, and bumps state_version. Unlike
	// UpdateAgent and UpdateAgentConfig, it permits soft-deleted rows (no
	// deleted_at IS NULL predicate) so maintenance sweeps scanning
	// IncludeDeleted: true can rewrite persisted config on retained
	// soft-deleted agents without touching deleted_at, last_seen, phase,
	// status, or pending_config. Preserves the row's recorded native Cloud
	// Run decision. Returns the new state version; ErrNotFound if the agent
	// does not exist; ErrVersionConflict if expectedVersion does not match.
	UpdateAgentAppliedConfigMaintenance(ctx context.Context, agentID string, expectedVersion int64, applied *AgentAppliedConfig) (int64, error)

	// FailSoftDeletedAgentReincarnation records reincarnation_state="failed"
	// (and, when applied is non-nil, restores applied_config and its
	// harness_config shadow; when moveRestore is non-nil, restores the source
	// broker assignment and optional runtime/placement) on a soft-deleted
	// agent, compare-and-set on expectedVersion, and bumps state_version. It
	// matches only rows with deleted_at IS NOT NULL and never writes
	// deleted_at, last_seen, phase, status, or pending_config. Returns the new
	// state version; ErrNotFound if the agent does not exist or is not
	// soft-deleted; ErrVersionConflict if expectedVersion does not match.
	FailSoftDeletedAgentReincarnation(ctx context.Context, agentID string, expectedVersion int64, applied *AgentAppliedConfig, now time.Time, moveRestore *MoveRestore) (int64, error)

	// SetAgentSoftDeleteOpID sets the agent's soft_delete_op_id to opID, or
	// clears it to NULL when opID is empty. It is the only writer of that
	// column: UpdateAgent and CreateAgent leave it untouched. It does not
	// check or bump state_version; the lifecycle transactions call it in the
	// same transaction as the guarded row write it belongs to.
	// Returns ErrNotFound if the agent doesn't exist.
	SetAgentSoftDeleteOpID(ctx context.Context, agentID, opID string) error

	// SetAgentSuspendPolicy sets the agent's suspend_policy ("auto" or "never")
	// if it differs from the stored value, reporting whether the row actually
	// transitioned. It is the single-purpose post-create writer for the column;
	// generic UpdateAgent must not write it. Like SetAgentSoftDeleteOpID, it
	// neither checks nor bumps state_version. Refuses soft-deleted rows
	// (deleted_at IS NULL predicate). Returns ErrInvalidInput if policy is not
	// a valid suspend policy, or ErrNotFound if the agent does not exist or is
	// soft-deleted.
	SetAgentSuspendPolicy(ctx context.Context, agentID, policy string) (changed bool, err error)

	// CountRunningNeverSuspendAgents returns the number of non-deleted agents
	// in the running phase with suspend_policy = "never", grouped by project
	// and runtime broker.
	CountRunningNeverSuspendAgents(ctx context.Context) ([]RunningNeverSuspendCount, error)

	// CountNeverSuspendAgentsInProject returns the number of non-deleted agents
	// (in any phase) in projectID with suspend_policy = "never". Used for
	// row-only enforcement of LimitMaxNeverSuspendAgentsPerProject inside the
	// writer transaction.
	CountNeverSuspendAgentsInProject(ctx context.Context, projectID string) (int64, error)

	// CountNeverSuspendAgents returns the total number of non-deleted agents
	// (in any phase) across all projects with suspend_policy = "never". Used
	// by the admin usage summary view.
	CountNeverSuspendAgents(ctx context.Context) (int64, error)

	// ListNeverSuspendAgents returns a narrow summary of every non-deleted
	// agent (in any phase) with suspend_policy = "never". Used by the admin
	// usage-by-limit view.
	ListNeverSuspendAgents(ctx context.Context) ([]NeverSuspendAgentSummary, error)

	// DeleteAgent removes an agent by ID.
	// It does not deactivate the agent's delegation edges or service-account
	// assignments, which have no foreign key to the agent. A caller must
	// deactivate them first, in the same transaction; callers are limited to
	// the allowlist of hack/check-store-delete-callers.sh.
	// Returns ErrNotFound if the agent doesn't exist.
	DeleteAgent(ctx context.Context, id string) error

	// LockAgentRows locks the rows of the given agents for the rest of the
	// enclosing transaction. On PostgreSQL it runs SELECT ... FOR UPDATE
	// with the rows ordered by ascending ID, so two transactions locking
	// overlapping sets always acquire the shared rows in the same order.
	// On SQLite it is a plain read (writes are already serialized). IDs
	// with no agent row are skipped. Must be called on the store passed to
	// a WithTx callback: outside a transaction it returns ErrInvalidInput
	// on every backend and locks nothing. Returns ErrInvalidInput for an ID
	// that is not a valid UUID.
	LockAgentRows(ctx context.Context, ids []string) error

	// ListAgents returns agents matching the filter criteria. With
	// opts.SortBy empty this is the legacy path (ORDER BY created DESC, id
	// DESC, opts.Cursor/CursorBinding decoded via the legacy cursor codec).
	// With opts.SortBy set to "created" or "updated", this is the real-SQL
	// sorted-mode total order: a keyset WHERE predicate bound to
	// opts.SortCursor (page 0 when nil), a limit+1 probe for NextCursor
	// exactly like the legacy path, and NextCursor minted as a v2 cursor via
	// EncodeAgentCursor using opts.CursorBinding. An unrecognized
	// opts.SortBy or opts.SortDir, or a non-empty legacy opts.Cursor, fails
	// closed with ErrInvalidInput. Used directly by the global endpoint's
	// sorted mode, which has no per-row read filter and so needs no narrow
	// AgentMember projection — unlike the project endpoint's
	// candidate-bounded ListAgentMembers above.
	ListAgents(ctx context.Context, filter AgentFilter, opts ListOptions) (*ListResult[Agent], error)

	// CountAgents returns the number of agents matching filter, applying the
	// exact predicate ListAgents does for its total count, but without
	// loading any rows. Used by the project sorted-mode candidate ceiling
	// as a cheap pre-check before any member row is read.
	CountAgents(ctx context.Context, filter AgentFilter) (int, error)

	// ListAgentMembers returns up to max agents matching filter, in the
	// sorted-mode total order for (sort, dir): sort="updated" orders by
	// COALESCE(last_activity_event, updated) dir, then created DESC, id
	// DESC; sort="created" orders by created dir, then id DESC. Each row
	// carries exactly the fields agentResource (pkg/hub/authz_capabilities.go)
	// reads, plus Phase/Created/Updated/LastActivityEvent for positioning
	// and stats — see AgentMember.
	//
	// max bounds the read so a candidate pool that grew past the caller's
	// ceiling check is still detected by the member read: when the true
	// candidate count exceeds max, exactly max rows are returned (the exact
	// order among untaken rows is unspecified in that case, since the
	// caller's only use of an over-max result is to refuse the request).
	ListAgentMembers(ctx context.Context, filter AgentFilter, sort, dir string, max int) ([]AgentMember, error)

	// CountAgentsByPhaseIDs returns the id and phase of every agent matching
	// filter, with no per-row authorization decision: it backs the global
	// endpoint's sorted-mode "stats" population. Callers pass filter with
	// Phase cleared, matching CountAgents/ListAgentMembers' "stats"
	// convention.
	CountAgentsByPhaseIDs(ctx context.Context, filter AgentFilter) ([]IDPhase, error)

	// ListAgentsWithStaleNonTerminalReincarnationState returns every agent
	// whose reincarnation_state is non-terminal and whose row has not been
	// updated since before olderThan. Backstop for the replica-safe
	// reincarnation sweep (design §3.7): catches an agent left claimed with
	// no matching non-terminal AgentReincarnation record for the main sweep
	// to find (e.g. the record was deleted).
	ListAgentsWithStaleNonTerminalReincarnationState(ctx context.Context, olderThan time.Time) ([]*Agent, error)

	// SetAgentRunID records runID as the agent's current run identity
	// (ptone/scion#2550) and returns the run_id the row held immediately
	// before the write, so a dispatch can later revert to exactly that
	// value. It is a narrow single-column write: it does not check or bump
	// state_version, so it neither conflicts with nor invalidates a
	// concurrent UpdateAgent, and UpdateAgent never writes run_id back.
	// Returns ErrNotFound if the agent doesn't exist.
	//
	// It refuses with ErrDeleteInProgress, writing nothing, when the row is
	// soft-deleted or a delete holds it (finalizing, or deleting under a live
	// lease; the start gate's rule). The check is part of the write, so a
	// delete claim and a run-ID write are ordered by the database: a claim
	// that lands first refuses the write, and a claim that lands after it
	// snapshots the new run ID.
	//
	// The same write appends the replaced run to the row's PreviousRunIDs
	// (AppendPreviousRunID, ptone/scion#3097), so a delete still names it
	// until the new run settles.
	//
	// When cred is non-nil it is created in the same transaction as the
	// run-ID write, with RunID set to runID: either both are recorded or
	// neither is.
	//
	// runID MUST be newly generated for this dispatch (a fresh UUID): the
	// lifecycle run attribution trusts an observed mint as a fresh run
	// (WP1 attribution design v2.8, section 6.1). Reusing an older run ID
	// here is a contract violation; the producer rejects detectable reuse
	// and fails closed, but an older run whose previous-run record was
	// cleared by a settle is not detectable. The single production caller
	// is pinned by pkg/hub TestSetAgentRunIDHasOneFreshMintCaller.
	SetAgentRunID(ctx context.Context, agentID, runID string, cred *AgentCredential) (previous string, err error)

	// SetAgentSSHHostKey records publicKey (an authorized_keys line) as the
	// SSH host key of the agent's run runID. The reported host key is bound
	// to the reporting agent's current run: the write applies only while
	// the stored run_id equals runID (non-empty) and no delete holds the
	// row, checked in the same statement. The first host key reported for
	// a run is kept; a repeat of the same key succeeds (unchanged).
	SetAgentSSHHostKey(ctx context.Context, agentID, runID, publicKey string) (SSHHostKeyResult, error)

	// CompareAndSwapAgentRunID sets the agent's run_id to newRunID only if
	// it currently equals expectedRunID, and reports whether it did. A
	// dispatch uses it to correct (or revert) the run ID it minted without
	// overwriting a newer run ID a later dispatch has since recorded. Like
	// SetAgentRunID it neither checks nor bumps state_version. A missing
	// agent reports false with no error. A swap also clears the row's
	// PreviousRunIDs: callers use it only to settle the run (the broker
	// reported the run its runtime holds, or a start landed and so replaced
	// every entry of the name), so no other run's entry is left to delete.
	CompareAndSwapAgentRunID(ctx context.Context, agentID, expectedRunID, newRunID string) (bool, error)

	// RevertAgentRunID is CompareAndSwapAgentRunID (mintedRunID to
	// previousRunID) for a dispatch the broker never acted on, and leaves
	// PreviousRunIDs untouched (ptone/scion#3097): the restored run may
	// itself be unsettled, so the runs listed before the dispatch may still
	// have entries. The list then holds the restored run too, which is
	// harmless: a delete skips the current run, and AppendPreviousRunID
	// drops it.
	RevertAgentRunID(ctx context.Context, agentID, mintedRunID, previousRunID string) (bool, error)

	// AdoptAgentRunID is CompareAndSwapAgentRunID (expectedRunID to
	// newRunID, clearing PreviousRunIDs) for the hub's heartbeat adoption
	// of a stranded run (ptone/scion#3661) and for the settle of an applied
	// succeeded launch report (ptone/scion#2965). The adoption is observed
	// with the adoption_source RunAdoptionSourceFrom(ctx) returns. It swaps
	// only while RunIDUpdatedAt is set and no later than unchangedSince, so a
	// run_id that changed and changed back after the caller's read is not
	// adopted. Like SetAgentRunID, it writes nothing while the row is
	// soft-deleted or a delete holds it, so a delete's claim snapshot never
	// misses the adopted run. It reports whether it swapped; a missing
	// agent reports false with no error.
	//
	// Every run-ID write that changes run_id (SetAgentRunID and the swaps)
	// also sets RunIDUpdatedAt in the same write; a write that leaves the
	// value unchanged does not.
	AdoptAgentRunID(ctx context.Context, agentID, expectedRunID, newRunID string, unchangedSince time.Time) (bool, error)

	// SettleLaunchedRun settles the run of an async launch whose succeeded
	// report was answered Completed (the launch had already ended, for
	// example RunningObserved, or the report is a resend after a settle that
	// failed or never ran): one conditional swap from f.FromRunID to
	// f.ToRunID, clearing PreviousRunIDs, applied only while the row still
	// holds f.FromRunID as both run_id and launch_run_id, run_id_updated_at
	// is set and no later than f.UnchangedSince, launch_id, runtime_broker_id
	// and generation equal the fence's, reincarnation_state is none or failed,
	// and the row is not soft-deleted and held by no delete (WP1 slice 3b,
	// ptone/scion#5927, ptone/scion#7200). It is observed as a run_adopt with
	// adoption_source cas. It reports whether it swapped; a missing agent
	// reports false with no error.
	SettleLaunchedRun(ctx context.Context, agentID string, f LaunchSettleFence) (bool, error)

	// RecordBrokerReportedRuns records that brokerID, which is not the
	// agent's assigned broker, reported a runtime entry of each listed
	// agent carrying the listed run (ptone/scion#3661): one row per
	// (agent, run, broker), upserted with seen_at = seenAt. The same call
	// deletes every row, of any broker, whose seen_at is before
	// pruneBefore. A run that cannot be recorded (for example, its agent
	// row was just removed) is skipped and reported in the returned error;
	// the others are still recorded.
	RecordBrokerReportedRuns(ctx context.Context, brokerID string, runs []BrokerReportedRun, seenAt, pruneBefore time.Time) error

	// RecordRuntimeOrphans records the instance orphans one complete
	// heartbeat inventory of brokerID reported (ptone/scion#7930). Each
	// orphan whose RuntimeTarget is in completeTargets is upserted on its
	// identity (kind, broker, target, project, slug, agent ID) with
	// last_seen_at = now and missed_inventories 0; a new row also gets
	// first_seen_at = now and is returned in created. Every other instance
	// row of brokerID on a target in completeTargets has missed_inventories
	// incremented and is deleted once it reaches removeAfter. Orphans on
	// other targets are ignored, and rows on other targets are untouched.
	// A failed write does not stop the others; the errors are joined.
	RecordRuntimeOrphans(ctx context.Context, brokerID string, completeTargets []string, orphans []RuntimeOrphan, now time.Time, removeAfter int) (created []RuntimeOrphan, err error)

	// RecordNFSOrphans records the kind=nfs_tree orphans observed by a hub
	// scan of shared NFS project storage (ptone/scion#7932). Every row is
	// recorded with kind=nfs_tree and broker_id="hub" (RuntimeOrphanBrokerHub);
	// runtime_target identifies the tree kind ("agent-root", "agent-home", or
	// "agent-secrets", share-qualified as "<share>/<tree>" when the hub's
	// workspace and shared-dir layouts use separate mounts) so home-<agentID>
	// and secrets-<agentID> for the same orphaned agent ID do not collide on
	// the unique index (kind, broker_id, runtime_target, project_id, slug,
	// agent_id). Each observed orphan is upserted with last_seen_at = now; a
	// new row also gets first_seen_at = now and is returned in created.
	// Existing kind=nfs_tree rows absent from orphans are removed ONLY when
	// complete is true (the scan finished without hitting the per-run
	// directory bound or skipping projects due to errors). Instance rows are
	// never touched. A failed write does not stop the others; errors are joined.
	RecordNFSOrphans(ctx context.Context, orphans []RuntimeOrphan, now time.Time, complete bool) (created []RuntimeOrphan, err error)

	// ListRuntimeOrphans returns the runtime orphans filter selects,
	// ordered by first_seen_at.
	ListRuntimeOrphans(ctx context.Context, filter RuntimeOrphanFilter) ([]RuntimeOrphan, error)

	// CountRuntimeOrphans returns the number of runtime orphans per
	// broker, kind and reason.
	CountRuntimeOrphans(ctx context.Context) ([]RuntimeOrphanCount, error)

	// AgentRunReportedSince reports whether a broker other than the
	// agent's assigned broker reported an entry of agentID carrying runID
	// at or after since (RecordBrokerReportedRuns).
	AgentRunReportedSince(ctx context.Context, agentID, runID string, since time.Time) (bool, error)

	// UpdateAgentStatus updates only status-related fields.
	// This is a partial update that doesn't require version checking.
	UpdateAgentStatus(ctx context.Context, id string, status AgentStatusUpdate) error

	// SetAgentWorkspacePlacement records where the agent's broker placed its
	// workspace on the latest start (see Agent.WorkspacePlacement). It is a
	// narrow single-column write that neither checks nor bumps
	// state_version. Returns ErrNotFound if the agent doesn't exist or is
	// soft-deleted (a soft-deleted row is never written).
	SetAgentWorkspacePlacement(ctx context.Context, agentID, placement string) error

	// SetAgentReportedImageDigest records the broker-resolved sha256 image
	// digest for the agent's dispatched run (see Agent.ReportedImageDigest).
	// When runID is non-empty, the write is fenced on the row's current run_id
	// matching runID. It is a narrow single-column write that neither checks
	// nor bumps state_version. Returns ErrNotFound if the agent doesn't exist,
	// is soft-deleted, or (when runID is non-empty) no longer holds that run_id.
	SetAgentReportedImageDigest(ctx context.Context, agentID, runID, digest string) error

	// SetAgentAnnotation sets one annotation on the agent, or removes it
	// when value is empty, leaving every other annotation as it is. Like
	// SetAgentWorkspacePlacement it is a narrow write that neither checks
	// nor bumps state_version. Returns ErrNotFound if the agent doesn't
	// exist or is soft-deleted.
	SetAgentAnnotation(ctx context.Context, agentID, key, value string) error

	// UpdateAgentExposedPorts updates only exposed port registrations.
	UpdateAgentExposedPorts(ctx context.Context, id string, ports []ExposedPort) error

	// MarkStaleAgentsOffline marks agents whose last heartbeat is older
	// than threshold as offline. Only affects agents with phase=running whose
	// activity is not a terminal sticky state (completed, limits_exceeded).
	// Returns the updated agent records for event publishing.
	MarkStaleAgentsOffline(ctx context.Context, threshold time.Time) ([]Agent, error)

	// MarkStalledAgents marks running agents as stalled when their last activity
	// event and last stall-suppressing live work predate the applicable cutoff
	// (cutoffs.Thinking for activity "thinking", cutoffs.Activity for all other
	// included activities) while they still have a recent heartbeat
	// (last_seen >= heartbeatRecency). Only affects agents with phase=running
	// whose activity is not a terminal sticky state or already stalled/offline.
	// Returns the updated agent records for event publishing.
	MarkStalledAgents(ctx context.Context, cutoffs StallCutoffs, heartbeatRecency time.Time) ([]Agent, error)

	// ListIdleSuspendCandidates returns non-deleted running agents holding a
	// suspend-eligible activity (state.SuspendEligibleActivities) whose
	// activity_since is non-NULL and predates cutoff, whose heartbeat
	// (last_seen) is at or after heartbeatRecency, and whose
	// last_live_process_at is NULL or predates liveWorkCutoff, ordered by
	// activity_since ascending (and id ascending as tiebreaker). When after is
	// non-nil, only rows strictly after (after.ActivitySince, after.ID) are
	// returned so sweeps can advance past non-resumable or already-queued rows.
	// Rows whose idle_suspend_claim_until is at or after backoffCutoff are not
	// returned: an abandoned idle suspend leaves its stamp (run_intent back to
	// running) as the backoff marker. A zero backoffCutoff disables that skip.
	// Offline agents and rows with a NULL activity_since are never returned. When
	// excludeNeverSuspend is true (lifecycle.never_suspend is on), rows with
	// suspend_policy = 'never' are excluded. A positive limit bounds the number of
	// rows returned.
	ListIdleSuspendCandidates(ctx context.Context, cutoff, heartbeatRecency, liveWorkCutoff, backoffCutoff time.Time, after *IdleSuspendCursor, limit int, excludeNeverSuspend bool) ([]Agent, error)

	// ClaimIdleSuspend atomically checks that agentID still satisfies cond on
	// the locked row (phase=running, matching run_id/activity/activity_since
	// past grace, recent heartbeat when HeartbeatRecency > 0, stale live work,
	// no start/delete/reincarnation claim, and no delivery since
	// activity_since), swaps run_intent to stopped, and sets
	// idle_suspend_claim_until to storeNow+cond.ClaimTTL (returned as
	// claimUntil). Returns ErrIdleSuspendPrecondition when any guard fails.
	ClaimIdleSuspend(ctx context.Context, agentID string, cond IdleSuspendCondition) (prior RunIntent, at time.Time, claimUntil time.Time, err error)

	// ClaimStalledSuspend atomically checks that agentID still satisfies cond on
	// the locked row (phase=running, activity=stalled, stalled_from_activity !=
	// initializing, matching run_id, stale live work, no start/delete/
	// reincarnation/active auto-suspend claim, and suspend_policy != never when
	// RequireSuspendPolicyAuto is true), swaps run_intent to stopped, sets
	// idle_suspend_claim_until to storeNow+cond.ClaimTTL, and records
	// auto_suspend_claim_reason="stalled". Returns ErrAgentNeverSuspend when
	// blocked by never_suspend, or ErrIdleSuspendPrecondition when any other
	// guard fails (ptone/scion#9593).
	ClaimStalledSuspend(ctx context.Context, agentID string, cond StalledSuspendCondition) (prior RunIntent, at time.Time, claimUntil time.Time, err error)

	// ListExpiredIdleSuspendClaims returns non-deleted agents whose
	// idle_suspend_claim_until is set and has expired on the store clock, with
	// run_intent=stopped and phase stopping, stopped or error: idle suspends
	// whose stop landed but whose suspended(idle) record did not (commit write
	// failure, hub restart, unknown stop outcome). Ordered by claim expiry, then
	// id. A positive limit bounds the rows returned. The caller records each one
	// with AgentStatusUpdate.IfIdleSuspendRecover.
	ListExpiredIdleSuspendClaims(ctx context.Context, limit int) ([]Agent, error)

	// ListAbandonedIdleSuspendClaims returns non-deleted agents still in phase
	// running whose idle_suspend_claim_until expired at least expiredFor ago on
	// the store clock, with run_intent=stopped: idle suspends whose stop never
	// landed. Ordered by claim expiry, then id; a positive limit bounds the
	// rows. Only rows with a heartbeat (last_seen) after the claim stamp are
	// returned: a heartbeat since proves the container is alive. The caller
	// abandons each with AbandonIdleSuspend.
	ListAbandonedIdleSuspendClaims(ctx context.Context, expiredFor time.Duration, limit int) ([]Agent, error)

	// AbandonIdleSuspend gives up an idle suspend whose stop never landed, under
	// the row lock and the store clock: it requires the exact claimUntil stamp,
	// expired at least expiredFor ago, the same runID, phase running,
	// run_intent=stopped written at intentAt (a newer stopped intent, for
	// example a membership hold's, is not reverted), no start claim,
	// reincarnation or deletion; then it reverts run_intent to running and
	// records message on the row. The stamp is KEPT as the backoff marker
	// (ClaimIdleSuspend and ListIdleSuspendCandidates skip a row whose stamp is
	// newer than the backoff); any user or hub lifecycle write clears it. Otherwise ErrIdleSuspendPrecondition, nothing written.
	AbandonIdleSuspend(ctx context.Context, agentID string, claimUntil time.Time, runID string, intentAt time.Time, expiredFor time.Duration, message string) error

	// ClearIdleSuspendClaim clears idle_suspend_claim_until on agentID.
	ClearIdleSuspendClaim(ctx context.Context, agentID string) error

	// MarkAgentDelivery records last_delivery_at on agentID under the row lock
	// when no active idle-suspend claim is held (evaluated against the store
	// clock) and the agent is running or starting, and returns the fresh Agent
	// snapshot (with IdleSuspendClaimActive populated from the store clock) and
	// claimActive for delivery/auto-wake classification.
	MarkAgentDelivery(ctx context.Context, agentID string) (agent *Agent, claimActive bool, err error)

	// MarkAgentContainerMissing moves a running (or stopping) agent whose
	// container its runtime broker no longer reports to phase=error with exit reason
	// container_missing. An exit reason that is more specific about why the
	// container went away (preempted, evicted) is kept, with its message and
	// exit code. The write is conditional (every check is in the
	// UPDATE's WHERE clause): the agent must still exist and not be
	// soft-deleted, still be assigned to brokerID, still be in phase running
	// or stopping, have no reincarnation in flight, and not have been seen (last_seen) at
	// or after cutoff. When any check fails it changes nothing and returns
	// (nil, nil), so a concurrent start,
	// restart, stop or heartbeat always wins. On success it returns the
	// updated record for event publishing.
	//
	// haltRuntime is the runtime of the complete inventory target that no
	// longer lists the container. When it is one RuntimeHaltEligible trusts,
	// and the agent's run intent is running with no start claim held, the
	// agent is moved to phase halted instead of error (same exit reason and
	// message rules): the platform ended a run that should still be running
	// (ptone/scion#4853). A returned record in phase halted means this call
	// halted it, and it is the only caller that sees that.
	MarkAgentContainerMissing(ctx context.Context, id, brokerID string, cutoff time.Time, haltRuntime, message string) (*Agent, error)

	// MarkAgentContainerMissingIfUnchanged is MarkAgentContainerMissing for a
	// caller that read the agent before a broker call and learned from that
	// call that the container is gone (ptone/scion#3470). On top of every
	// MarkAgentContainerMissing guard, the conditional UPDATE also requires
	// phase running (not stopping), that the row's state_version and run_id
	// still equal pre's (so a start, restart or other versioned write since
	// the read wins) and that no start claim of any kind (start, restart,
	// stop) is held. Returns (nil, nil) when any check fails. It never
	// halts: the phase written is always error.
	MarkAgentContainerMissingIfUnchanged(ctx context.Context, id, brokerID string, cutoff time.Time, pre ContainerMissingPrecondition, message string) (*Agent, error)

	// ClearAgentRuntimeTarget removes the runtime target and any runtime
	// target candidate recorded in an agent's applied config
	// (AgentAppliedConfig.RuntimeTarget, RuntimeTargetCandidate). With
	// recordPending it also records the pending target
	// (AgentAppliedConfig.RuntimeTargetPending): the target it removes, else
	// the pending target already recorded, else RuntimeTargetPendingDefault.
	// It changes no other applied-config key. When it removes a target or
	// candidate it bumps state_version by exactly one, so a writer holding a
	// read from before the clear gets ErrVersionConflict from UpdateAgent
	// instead of writing the old target back; it returns cleared=true and the
	// new state_version. Recording only the pending target does not bump
	// state_version (cleared=false). The write is conditional on the stored
	// applied config and state_version being unchanged since they were read
	// (and the row is locked for the read where supported); when a concurrent
	// write wins, the row is re-read and the clear retried a bounded number
	// of times, after which an error is returned. It writes nothing
	// (cleared=false) when there is nothing to change, when the applied
	// config is empty, NULL or the JSON literal null, or when the agent does
	// not exist.
	ClearAgentRuntimeTarget(ctx context.Context, id string, recordPending bool) (cleared bool, newVersion int64, err error)

	// SetAgentRuntimeTarget sets the runtime target and runtime target
	// candidate in an agent's applied config (AgentAppliedConfig.RuntimeTarget,
	// RuntimeTargetCandidate; an empty value removes the key) and, when the
	// target is not empty, removes the pending target
	// (RuntimeTargetPending). It changes nothing else: no other applied-config
	// key, no other column, and not state_version. The write is conditional
	// on state_version still being expectedVersion (the version the caller
	// read), so a report based on a read from before ClearAgentRuntimeTarget,
	// which bumps state_version, is rejected. It returns written=false, with
	// no error, when the version no longer matches, the applied config
	// changed concurrently, or the agent does not exist.
	SetAgentRuntimeTarget(ctx context.Context, id string, expectedVersion int64, target, candidate string) (written bool, err error)

	// SetAgentNativeCloudRun sets (native true) or removes (native false)
	// AgentAppliedConfig.NativeCloudRun in an agent's applied config and
	// changes nothing else: no other applied-config key, no other column,
	// and not state_version, so a dispatch can record it before its broker
	// call without conflicting with its caller's own later write. The read
	// and write run in one transaction, retried when the applied config
	// changes concurrently. Returns ErrNotFound when no live row exists.
	//
	// It is the only writer of that key: every other write of the applied
	// config (UpdateAgent, UpdateAgentConfig, CreateAgent and the rest)
	// keeps the value the row holds, whatever the caller's copy says.
	SetAgentNativeCloudRun(ctx context.Context, id string, native bool) error

	// FindOrphanedAgents returns agents whose RuntimeBrokerID references a broker
	// that is offline or does not exist, and who are not in terminal states
	// (stopped, error). Agents assigned to the given currentBrokerID are excluded.
	// This guards against reassigning agents that belong to active remote brokers
	// in multi-broker setups.
	FindOrphanedAgents(ctx context.Context, currentBrokerID string) ([]*Agent, error)

	// ReassignAgentsToBroker bulk-updates the RuntimeBrokerID of the given agents
	// to the specified broker ID. Returns the number of agents updated.
	ReassignAgentsToBroker(ctx context.Context, agents []*Agent, brokerID string) (int, error)

	// ReassignProjectBroker updates projects whose DefaultRuntimeBrokerID
	// matches oldBrokerID to point to newBrokerID. Only projects whose current
	// default broker is offline or missing are updated — projects pointing to
	// active remote brokers are left untouched. Returns the number of projects
	// updated.
	ReassignProjectBroker(ctx context.Context, oldBrokerID, newBrokerID string) (int, error)

	// SetAgentPinnedRuntimeTarget compare-and-sets an agent's placement:
	// runtime_broker_id must equal expected.RuntimeBrokerID ("" also matches
	// NULL) and the pin columns must match the rest of expected (NULL when
	// expected.RuntimeTargetID is ""). It writes runtime_broker_id and the
	// pin from next and bumps state_version in the same conditional update,
	// so a stale UpdateAgent conflicts instead of reverting the move. next
	// must be complete (it never unpins): ErrInvalidPinnedPlacement. A miss
	// returns ErrPinnedPlacementChanged; a missing agent ErrNotFound.
	SetAgentPinnedRuntimeTarget(ctx context.Context, agentID string, expected, next PinnedPlacement) (*Agent, error)

	// RestoreUnpinnedAgentPlacement atomically reverts an agent's placement from
	// expected (a pinned flat placement written by an in-flight legacy -> flat
	// move) back to an unpinned legacy Runtime Broker, clearing all three
	// pinned_* columns and bumping state_version by 1.
	//
	// This method exists solely for rolling back an incomplete legacy -> flat
	// move (live rollback and stale-reincarnation sweep). It must never be
	// called by forward lifecycle or move paths.
	RestoreUnpinnedAgentPlacement(ctx context.Context, agentID string, expected PinnedPlacement, legacyBrokerID string) (*Agent, error)

	// AggregateAgentHealth returns lightweight health-oriented counts and lists
	// for the health-summary endpoint without fetching full agent records.
	// This avoids the O(N) deserialization cost of ListAgents on large installations.
	AggregateAgentHealth(ctx context.Context) (*AgentHealthAggregate, error)

	// --- T1 async agent create (design t1-async-create-v11.md §3.3) ---
	// These are the only writers of the launch_* columns. Each runs as a
	// single row-locked transaction. See launch.go for the supporting types.
	//
	// Each of these methods opens its own transaction and must not be called
	// from inside WithTx: the entadapter implementation cannot nest a second
	// transaction inside the ambient one WithTx provides, and returns an
	// error (or, for RunLaunchReaperTick, ReaperTickUnavailable) instead.

	// BeginLaunch starts a new create launch for agentID. A create start claim on the
	// row is linked to the new launch (see SettleEndedLaunchClaim). The caller must start its
	// monotonic remaining-budget timer BEFORE calling this (§3.4). Any
	// previous active launch on the row becomes implicitly superseded (its ID
	// no longer matches launch_id). kind must be LaunchKindCreate; any
	// other value returns an error wrapping ErrInvalidInput (start and
	// restart use BeginStartLaunch). It resets launch_prior_phase and
	// launch_revoke_on_fail, so an earlier start launch's values never
	// carry over. Returns ErrInvalidPhase when the agent's current phase is
	// not created or provisioning. Returns ErrNotFound if the agent doesn't
	// exist.
	BeginLaunch(ctx context.Context, agentID, kind string, timeout time.Duration) (launchID string, err error)

	// BeginLaunchWithOptions is BeginLaunch with the dispatcher's options:
	// opts.RunID is the run beginRun minted for this launch, bound as the
	// launch's launch_run_id only when the row still holds it (otherwise
	// ""). Only opts.RunID is used for a create launch. BeginLaunch is
	// BeginLaunchWithOptions with zero options (no binding).
	BeginLaunchWithOptions(ctx context.Context, agentID, kind string, timeout time.Duration, opts BeginLaunchOptions) (launchID string, err error)

	// BeginStartLaunch starts a new start or restart launch for agentID
	// (ptone/scion#4669), with BeginLaunch's other rules. kind must be
	// LaunchKindStart or LaunchKindRestart; any other value returns an error
	// wrapping ErrInvalidInput. A start is accepted only on phase starting
	// (the phase the start dispatch wrote); a restart on starting, running
	// or stopped, and it moves the phase to starting, bumping state_version
	// when that changes the phase. Any other phase returns ErrInvalidPhase.
	// It writes opts into launch_prior_phase and launch_revoke_on_fail and
	// leaves the resume memory (launch_resume_phase) untouched. A user
	// start claim (for a start) or a restart claim (for a restart) on the
	// row is linked to the new launch, so its end settles that claim.
	BeginStartLaunch(ctx context.Context, agentID, kind string, timeout time.Duration, opts BeginLaunchOptions) (launchID string, err error)

	// MarkLaunchAccepted records that a broker (owner) has claimed launchID:
	// if owner is currently empty on the row, sets it, and if phase is
	// "created", moves it to "provisioning" (bumping state_version when phase
	// changes so a concurrent stale UpdateAgent cannot rewind phase). Returns
	// ErrNotFound if the agent doesn't exist. Otherwise never returns an error
	// for a stale caller: if the row's launch_id no longer matches launchID
	// (superseded) or the launch has already ended, this is a no-op that
	// returns the current row unchanged, with a nil error — callers detect
	// that case by comparing the returned Agent's LaunchID/LaunchState against
	// the launchID they hold.
	MarkLaunchAccepted(ctx context.Context, agentID, launchID, owner string) (Agent, error)

	// EndLaunch ends launchID with the given reason if it is still the
	// agent's current, active launch. No-op if launch_id no longer matches or
	// the launch has already ended. Does not bump state_version. Used by the
	// dispatcher's not_launched cases (design §3.4).
	EndLaunch(ctx context.Context, agentID, launchID, reason string) error

	// EndLaunchWithCode is EndLaunch that also records code as the launch
	// error (launch_error), under the same conditions and in the same
	// write. It does not change the phase. The dispatcher uses it for the
	// not_launched cases that are failures, so a client following the
	// launch sees why it ended.
	EndLaunchWithCode(ctx context.Context, agentID, launchID, reason, code string) error

	// ApplyLaunchReport evaluates a broker's launch report against the
	// current row and applies the resulting state transition, per the
	// ordered rule list in design §3.7. Bumps state_version on a terminal
	// apply (succeeded/failed), a reaper-refining apply, or any progress
	// apply that changes phase or message.
	ApplyLaunchReport(ctx context.Context, agentID, brokerID string, r LaunchReport) (LaunchReportAnswer, Agent, error)

	// RunLaunchReaperTick runs one tick of the launch deadline/staleness
	// reaper (design §3.7): a single hand-built transaction holding the
	// transaction-scoped advisory lock store.LockAgentLaunchDeadline, which
	// arms/disarms cluster-wide staleness detection and reaps overdue
	// launches. Synchronous, bounded by a 10s internal timeout; safe to call
	// from a 15s ticker on every replica.
	RunLaunchReaperTick(ctx context.Context, p ReaperParams) (ReaperTickResult, error)

	// --- Backend-driven agent delete (design ptone/scion#2483 §2.1) ---

	// UpdateAgentDeletion is the only writer of the deletion_* columns. In
	// one transaction (row-locked where the dialect supports it) it reads
	// the agent, evaluates pred against that row (see
	// DeletionPredicate.Matches), and, when it holds, applies set and bumps
	// state_version, so a stale whole-row UpdateAgent gets ErrVersionConflict
	// instead of clobbering phase or deletion fields. Returns affected=1 when
	// it wrote, and affected=0 with a nil error when the predicate did not
	// hold or the agent does not exist. Must not be called from inside
	// WithTx.
	UpdateAgentDeletion(ctx context.Context, id string, pred DeletionPredicate, set DeletionFields) (affected int, err error)

	// ListHeldDeletionAgents returns live agents (and, when softDeleteCutoff
	// is non-nil, soft-deleted agents with deleted_at < *softDeleteCutoff)
	// whose deletion_state is "held" and whose deletion_next_retry_at is nil
	// or at/before readyBefore (plus crash-expired deleting/capture_pending
	// rows), ordered by deletion_next_retry_at ASC, id ASC.
	// Up to limit rows are returned (limit <= 0 defaults to 100).
	ListHeldDeletionAgents(ctx context.Context, readyBefore time.Time, softDeleteCutoff *time.Time, limit int) ([]Agent, error)

	// --- Run intent (see run_intent.go) ---
	// These, plus BackfillRunIntent, are the only writers of run_intent and
	// run_intent_at. None of them bumps state_version, and UpdateAgent and
	// CreateAgent never write either column. Like the launch methods, each
	// opens its own transaction and must not be called from inside WithTx.

	// SetRunIntent records the desired run state of agentID. The time is read
	// from the store clock inside the write transaction, under the row lock,
	// and is max(now, stored run_intent_at + 1µs), so successive writes to a
	// row are strictly ordered by run_intent_at even if the clock steps
	// backwards. Returns the stored time. Returns ErrNotFound if the agent
	// doesn't exist and ErrInvalidInput for an unknown intent.
	SetRunIntent(ctx context.Context, agentID string, intent RunIntent) (time.Time, error)

	// SwapRunIntent is SetRunIntent that also returns the intent the row
	// held before the write ("" for none), read under the same row lock.
	// Used for user-initiated lifecycle actions, which preempt any active
	// idle-suspend claim in the same write.
	//
	// SetRunIntent and SwapRunIntent return ErrDeleteInProgress, and write
	// nothing, for RunIntentRunning on a row a delete holds
	// (DeletionHoldsRow) or a soft-deleted row (ptone/scion#2550).
	SwapRunIntent(ctx context.Context, agentID string, intent RunIntent) (prior RunIntent, at time.Time, err error)

	// SwapSystemRunIntent is SwapRunIntent for system-initiated writers (such as
	// stalled auto-suspend and membership-loss hold): it yields with
	// ErrIdleSuspendPrecondition, writing nothing and preserving
	// idle_suspend_claim_until, whenever an unexpired idle-suspend claim is held
	// on the locked row.
	SwapSystemRunIntent(ctx context.Context, agentID string, intent RunIntent) (prior RunIntent, at time.Time, err error)

	// SwapAutoSuspendRunIntent is SwapSystemRunIntent for stalled auto-suspend:
	// when requireSuspendPolicyAuto is true (lifecycle.never_suspend is on), it
	// additionally checks under the same row lock whether suspend_policy == "never"
	// and yields with ErrAgentNeverSuspend if so.
	SwapAutoSuspendRunIntent(ctx context.Context, agentID string, intent RunIntent, requireSuspendPolicyAuto bool) (prior RunIntent, at time.Time, err error)

	// RevertRunIntent sets run_intent to `to` only if the row still holds
	// `from` written at exactly fromAt (the value SetRunIntent returned);
	// run_intent_at is left unchanged. It reports whether the row changed.
	// Used by system-initiated stops whose dispatch failed. A revert to
	// RunIntentRunning on a row a delete holds (DeletionHoldsRow) or a
	// soft-deleted row writes nothing and reports false (ptone/scion#2550).
	RevertRunIntent(ctx context.Context, agentID string, from RunIntent, fromAt time.Time, to RunIntent) (bool, error)

	// BackfillRunIntent sets run_intent for every agent whose run_intent is
	// NULL: running for phase running or starting, stopped otherwise. It
	// returns the number of rows written. Idempotent.
	BackfillRunIntent(ctx context.Context) (int, error)

	// --- Start claim (see start_claim.go) ---
	// These, plus a create launch's terminal write, are the only writers of
	// the start_claim_* columns. None of them bumps state_version, and
	// UpdateAgent and CreateAgent never write the columns. Every time is read
	// from the store clock inside the method's transaction, under the row
	// lock; callers pass durations only. Each opens its own transaction and
	// must not be called from inside WithTx.

	// ClaimAgentStart takes a live claim of a start kind (any kind except
	// StartClaimStop) for agentID, owned by owner, with a lease of ttl, and
	// records run intent running in the same write (run_intent_at strictly
	// increasing, as SetRunIntent). It requires that no claim is held, the
	// agent is not deleted or being deleted, and no reincarnation is in
	// flight. Returns ErrDeleteInProgress when a delete holds the row or the
	// agent is soft-deleted (as SwapRunIntent does for a running intent),
	// *ClaimHeldError when a claim is held, ErrClaimPredicate when the agent
	// is otherwise not eligible, and ErrNotFound when it does not exist.
	ClaimAgentStart(ctx context.Context, agentID, owner string, kind StartClaimKind, target string, ttl time.Duration) (StartClaim, error)

	// ClaimAgentStop takes a live claim of kind StartClaimStop, used while a
	// queued stop recorded at intentAt is applied. It requires that no claim
	// is held and that run intent is still stopped at exactly intentAt; it
	// does not change run intent. Errors as ClaimAgentStart.
	ClaimAgentStop(ctx context.Context, agentID, owner string, intentAt time.Time, ttl time.Duration) (StartClaim, error)

	// RenewAgentStart extends a live claim's lease to now+ttl. It applies
	// only when the row still holds claimID, owned by owner, live, with an
	// unexpired lease. held=false (no error) means the claim is lost. An
	// error means the outcome is unknown.
	RenewAgentStart(ctx context.Context, agentID, claimID, owner string, ttl time.Duration) (held bool, err error)

	// MarkStartUnconfirmed moves a live claim to unconfirmed with a hold of
	// hold, under the same predicate as RenewAgentStart.
	MarkStartUnconfirmed(ctx context.Context, agentID, claimID, owner string, hold time.Duration) (held bool, err error)

	// ReleaseAgentStart clears a live claim, under the same predicate as
	// RenewAgentStart.
	ReleaseAgentStart(ctx context.Context, agentID, claimID, owner string) (held bool, err error)

	// ReleaseSupersededStart clears claimID, in any state and of any kind,
	// when run intent is stopped at exactly stopIntentAt: a stop accepted at
	// stopIntentAt superseded it. A claim taken after that stop wrote a newer
	// run_intent_at, so an older stop never releases it.
	ReleaseSupersededStart(ctx context.Context, agentID, claimID string, stopIntentAt time.Time) (released bool, err error)

	// DemoteExpiredStartClaim moves claimID from live to unconfirmed, with
	// the kind's hold from holds, when its lease has expired on the store
	// clock and the agent has no active launch. A renew that commits first
	// wins.
	DemoteExpiredStartClaim(ctx context.Context, agentID, claimID string, holds StartClaimHolds) (demoted bool, err error)

	// DemoteOwnerStartClaims moves every live claim whose owner starts with
	// ownerPrefix to unconfirmed, whatever its lease, except on agents with
	// an active launch. Used when a hub replica restarts under the same pod
	// name: claims owned by its previous process can no longer be renewed.
	// excludeOwner (this process's own owner value) is never demoted.
	DemoteOwnerStartClaims(ctx context.Context, ownerPrefix, excludeOwner string, holds StartClaimHolds) (int, error)

	// ConvertUnconfirmedToStop replaces the unconfirmed claim claimID with a
	// live stop-kind claim owned by owner, with a lease of ttl, when the agent
	// has no active launch. It is taken before the hub stops a container an
	// unconfirmed start left running, so no start can claim the agent while
	// that stop is applied. Returns ErrDeleteInProgress when the row is
	// soft-deleted or delete-held (DeletionHoldsRow), and ErrClaimPredicate
	// when the claim changed.
	ConvertUnconfirmedToStop(ctx context.Context, agentID, claimID, owner string, ttl time.Duration) (StartClaim, error)

	// ReleaseUnconfirmedStart clears claimID when it is unconfirmed and the
	// agent has no active launch.
	ReleaseUnconfirmedStart(ctx context.Context, agentID, claimID string) (released bool, err error)

	// SettleEndedLaunchClaim applies LaunchEndClaimSettlement to a start
	// claim (claimID) linked to the agent's launch (the launch the claim was
	// linked to at BeginLaunch or BeginStartLaunch: a create claim to a create
	// launch, a user claim to a start, a restart claim to a restart), when
	// that launch has ended without settling it. No-op when the launch is
	// active, the claim changed, the claim is not linked to the agent's
	// current launch, or the end reason settles nothing. A claim taken after
	// a launch ended is never linked to it.
	SettleEndedLaunchClaim(ctx context.Context, agentID, claimID string) (changed bool, err error)

	// ListAgentsWithStartClaim returns every non-deleted agent that holds a
	// start claim.
	ListAgentsWithStartClaim(ctx context.Context) ([]*Agent, error)

	// StoreClock reads the store clock: Postgres now(), or the single SQLite
	// process's clock. The columns written on this clock are run_intent_at,
	// every start_claim_* time, agent_recovery observed_at and
	// first_absent_at, broker_target_inventory last_complete_inventory_at
	// and the launch_* times; comparisons against them (hold expiry,
	// observation freshness) use it. Broker last_heartbeat and connected_at
	// are written on the hub process clock instead, so on Postgres they are
	// not comparable with store-clock times.
	StoreClock(ctx context.Context) (time.Time, error)

	// ClaimAgentReincarnation records a reincarnation as pending (state
	// pending, reincarnation_updated_at=at) and bumps state_version, when the
	// row is live and not delete-held (DeletionHoldsRow), is still at
	// expectedVersion, holds no start claim, and has no reincarnation in
	// flight. Returns the new state_version. ErrDeleteInProgress when the row
	// is soft-deleted or held by a delete, ErrVersionConflict when the
	// version moved, *ClaimHeldError when a start claim is held,
	// ErrClaimPredicate when a reincarnation is in flight.
	ClaimAgentReincarnation(ctx context.Context, agentID string, expectedVersion int64, at time.Time) (int64, error)

	// --- Runtime observations (see start_claim.go) ---

	// RecordRecoveryObservations writes one heartbeat's observations in one
	// transaction: it reads the store clock, upserts each observation whose
	// target is in completeTargets (observations of other targets are
	// ignored), keeping first_absent_at across consecutive absent
	// observations, and upserts broker_target_inventory for each complete
	// target. Returns the store-clock time written.
	RecordRecoveryObservations(ctx context.Context, brokerID string, completeTargets []string, obs []RecoveryObservation) (time.Time, error)

	// GetRecoveryObservations returns the stored observations of the given
	// agents, keyed by agent ID. Agents with none are absent from the map.
	GetRecoveryObservations(ctx context.Context, agentIDs []string) (map[string]RecoveryObservationRecord, error)

	// ListBrokerTargetInventory returns a broker's per-target complete
	// inventory times.
	ListBrokerTargetInventory(ctx context.Context, brokerID string) ([]BrokerTargetInventory, error)
}

// AgentFilter defines criteria for filtering agents.
type AgentFilter struct {
	ProjectID       string
	RuntimeBrokerID string
	Phase           string
	// Activity, when non-empty, restricts results to agents whose runtime
	// activity equals this value (e.g. "waiting_for_input"). omitempty keeps
	// list cursor bindings (a hash of the encoded filter) unchanged when unset.
	Activity       string `json:",omitempty"`
	OwnerID        string
	IncludeDeleted bool // If true, include soft-deleted agents in results

	// OrRunIntent, when non-empty, widens Phase: an agent matches when its
	// phase equals Phase OR its run_intent equals OrRunIntent. When Phase is
	// empty it filters on run_intent alone. omitempty keeps list cursor
	// bindings (a hash of the encoded filter) unchanged when it is unset.
	OrRunIntent string `json:",omitempty"`

	// OrActiveIdleClaim, when true alongside non-empty Phase and OrRunIntent,
	// also matches agents holding an unexpired idle_suspend_claim_until >
	// storeNow (used by stop-all when lifecycle.idle_suspend is enabled;
	// omitted when off so ListAgents incurs zero extra store-clock query).
	OrActiveIdleClaim bool `json:",omitempty"`

	// MemberOrOwnerProjectIDs, when non-empty, restricts results to agents
	// whose project_id is in this set OR whose owner_id matches OwnerID.
	// OwnerID and this field are combined with OR (not AND) when both are set.
	MemberOrOwnerProjectIDs []string

	// MemberProjectIDs, when non-empty, restricts results to agents whose
	// project_id is in this set. Unlike MemberOrOwnerProjectIDs, this is NOT
	// combined with OwnerID — it filters strictly by project ID membership.
	MemberProjectIDs []string

	// ExcludeOwnerID, when non-empty, excludes agents whose owner_id matches
	// this value. Used with MemberProjectIDs to return "shared" agents (in a
	// member project but not personally created).
	ExcludeOwnerID string

	// AncestorID, when non-empty, restricts results to agents whose ancestry
	// chain contains the given principal ID (transitive access via creation lineage).
	AncestorID string

	// CreatedBy, when non-empty, restricts results to agents whose
	// created_by equals this value exactly. It is always ANDed with every
	// other filter. The user delete guard uses it to find agents a user's
	// schedules started, which record the user only as created_by
	// (ptone/scion#2769). omitempty keeps list cursor bindings unchanged
	// when it is unset.
	CreatedBy string `json:",omitempty"`

	// Labels, when non-empty, restricts results to agents whose labels
	// contain all specified key-value pairs (AND semantics).
	Labels map[string]string

	// LabelKeys, when non-empty, restricts results to agents whose labels
	// contain all specified keys regardless of value (AND semantics).
	// omitempty keeps list cursor bindings unchanged when unset.
	LabelKeys []string `json:",omitempty"`

	// AuthorizedProjectIDs, when non-nil, restricts results to agents whose
	// project_id is in this set. This is used by scope-aware list authorization
	// to push the resolved ScopeSet into the SQL query so pagination and totals
	// reflect only the authorized set. A nil value means no authorization
	// filtering. An empty non-nil slice means no agents are authorized.
	AuthorizedProjectIDs []string

	// ExcludedProjectIDs, when non-nil, excludes agents whose project_id is in
	// this set from the result. RS2: used when a system-wide admin has project-
	// scoped constraints that block the list permission for specific projects.
	// An empty or nil slice means no exclusions.
	ExcludedProjectIDs []string

	// RequestedOwnerID, when non-empty, restricts results to agents whose
	// owner_id matches this value. Unlike OwnerID (which participates in the
	// OR-based Mine/Shared classification via MemberOrOwnerProjectIDs), this
	// field is always combined with every other filter using AND. It exists
	// so an explicit caller-supplied owner filter (e.g. CLI `--owner`, hub
	// query param `ownerId`) can never be folded into the classification OR
	// clause and widen results beyond "agents owned by exactly this
	// principal" (ptone/scion#2146).
	RequestedOwnerID string

	// HarnessConfig, when non-empty, restricts results to agents whose
	// resolved AppliedConfig.HarnessConfig equals this value. The Ent
	// adapter backs this with a dedicated, plain-equality column
	// (harness_config, pkg/ent/schema/agent.go) kept in sync with
	// AppliedConfig.HarnessConfig on every write, rather than parsing or
	// pattern-matching AppliedConfig's JSON at query time (ptone/scion#2146).
	HarnessConfig string

	// GCPServiceAccountID, when non-empty, restricts results to agents whose
	// applied GCP identity (AppliedConfig.GCPIdentity.ServiceAccountID) names
	// this registered service account. Always ANDed with every other filter.
	// It backs the per-account "agents using it" view (ptone/scion#4018).
	// Unlike HarnessConfig there is no shadow column: the predicate reads the
	// applied_config JSON, which is acceptable for a read-only view that is
	// always combined with a project filter. omitempty keeps list cursor
	// bindings unchanged when it is unset.
	GCPServiceAccountID string `json:",omitempty"`

	// IDs, when non-nil, restricts results to agents whose ID is in this set.
	// Always combined with every other filter (including AuthorizedProjectIDs)
	// using AND — it narrows, it never substitutes for authorization. A nil
	// value means no restriction. An empty non-nil slice means no agents
	// match (fail closed, mirroring AuthorizedProjectIDs).
	//
	// This backs relationship queries such as CLI `--ancestors`, where the
	// caller supplies a set of IDs found in another agent's Ancestry chain.
	// Some of those IDs may name users rather than agents (Ancestry mixes
	// both); those simply match no row here, which is how "skip entries that
	// are users" falls out without extra bookkeeping. It is deliberately NOT
	// implemented by fetching each ID individually — doing so would bypass
	// whatever authorization predicate (AuthorizedProjectIDs, etc.) the
	// caller composed this filter with, and future relationship-based
	// visibility (ptone/scion#2128) needs a single choke point to widen.
	IDs []string

	// LineageRootID, when non-empty, restricts results to the agent whose ID
	// equals this value OR whose Ancestry chain contains it — i.e. the root
	// principal plus every agent descended from it, at any depth. It is an
	// internal OR of two sub-conditions, but that OR is itself ANDed with
	// every other filter (including AuthorizedProjectIDs), the same
	// composition pattern already used for MemberOrOwnerProjectIDs above:
	// the OR only decides which rows count as "in the root's lineage", it
	// never widens past the authorization predicate. A root the caller is
	// not authorized to see simply yields no matches, not an error or a
	// disclosure.
	//
	// Backs CLI `--lineage`, which is a CREATION-TREE query, not a
	// messaging-permission query — it says nothing about who the reference
	// agent may message under any message mode (scion set-message-mode),
	// which can be a different, smaller set. The root ID this field is set
	// to is computed client-side (see resolveLineageRootID in cmd/list.go):
	// the reference's direct parent, or the reference itself when it has no
	// parent at all (an empty Ancestry), when its parent is a user rather
	// than an agent, or when its only recorded parent is an agent the
	// caller cannot list. The latter two both root at self because the
	// caller cannot tell them apart; a length-1 parent the caller *can* list
	// roots at that parent.
	//
	// "Parent is a user" cannot be decided from len(Ancestry) alone: a
	// child can inherit a length-1, agent-only Ancestry from a creator
	// whose own Ancestry was itself empty (see resolveLineageRootID's doc
	// for exactly when this happens). Determining "is the parent a user"
	// therefore requires resolving a length-1 Ancestry entry through the
	// caller's authorized list (never a bare per-ID fetch) rather than a
	// purely local length check; an Ancestry of two or more entries never
	// needs this, since its last entry is always an agent ID by
	// construction. The root ID handed to this field may therefore be a
	// USER principal ID, not only an agent ID — the OR predicate treats
	// either the same way, since IDEQ simply never matches a user ID and
	// ancestryContains still finds that user's descendants.
	LineageRootID string

	// Query, when non-nil, applies structured filter-query predicates (from
	// pkg/filterquery) to the agent list. It is always ANDed with every other
	// filter field, including AuthorizedProjectIDs and ExcludedProjectIDs — it
	// narrows results and never widens authorization. omitempty keeps existing
	// cursor bindings unchanged when unset.
	Query *QueryTerms `json:",omitempty"`
}

// QueryOp classifies the predicate operation of a QueryTerm.
type QueryOp string

const (
	// QueryOpEq matches field equality against any value in QueryTerm.Values (IN / OR).
	QueryOpEq QueryOp = "eq"
	// QueryOpHasKey matches rows whose map/JSON column (e.g. labels) contains any key in Values.
	QueryOpHasKey QueryOp = "has_key"
	// QueryOpLabelEq matches rows whose labels column contains any key=value pair in Values.
	QueryOpLabelEq QueryOp = "label_eq"
)

// QueryTerm is one validated, reference-resolved predicate clause pushed down
// into store queries. Values within a term are ORed; terms in QueryTerms are ANDed.
// Negate inverts the whole term: NOT (v1 OR v2 ...).
type QueryTerm struct {
	Field  string   `json:"field"`
	Values []string `json:"values"`
	Negate bool     `json:"negate,omitempty"`
	Op     QueryOp  `json:"op"`
}

// QueryTerms is the store-level representation of a parsed filter query.
type QueryTerms struct {
	Terms       []QueryTerm `json:"terms,omitempty"`
	Text        string      `json:"text,omitempty"`
	ExcludeText []string    `json:"excludeText,omitempty"`
}

// AgentMember is the narrow projection ListAgentMembers reads for
// sorted-mode candidate evaluation. It carries exactly the fields pkg/hub's
// agentResource(*Agent) reads — ID, OwnerID, ProjectID, Labels, Ancestry —
// plus Phase, Created, Updated and LastActivityEvent for positioning
// (pkg/store/agentsort) and stats.
//
// The projection is defined as "exactly the fields agentResource reads", not
// as an independently maintained field list: ToAgent is the single
// construction path a caller must use to build a Resource from a member, so
// that a future agentResource input agentResource gains but AgentMember
// lacks is caught by the equality gate described on ToAgent, rather than
// silently widening what the hub's race re-check can miss (the hub-side
// non-waivable member/full equality test is the gate that exercises this).
type AgentMember struct {
	ID        string
	OwnerID   string
	ProjectID string
	Labels    map[string]string
	Ancestry  []string

	Phase             string
	Created           time.Time
	Updated           time.Time
	LastActivityEvent time.Time
}

// ToAgent copies m's fields into a new Agent, leaving every other field
// zero. It is the one construction path for building an authorization
// Resource from a member row: callers must derive it as
// agentResource(m.ToAgent()), never by hand-listing AgentMember's fields, so
// that comparing that Resource against agentResource(fullRow) in the hub's
// race re-check actually proves the two rows agree on every input the kernel
// reads, not just the ones some earlier author remembered to copy here.
func (m AgentMember) ToAgent() *Agent {
	return &Agent{
		ID:                m.ID,
		OwnerID:           m.OwnerID,
		ProjectID:         m.ProjectID,
		Labels:            m.Labels,
		Ancestry:          m.Ancestry,
		Phase:             m.Phase,
		Created:           m.Created,
		Updated:           m.Updated,
		LastActivityEvent: m.LastActivityEvent,
	}
}

// IDPhase is one row of CountAgentsByPhaseIDs' narrow projection: an agent id
// and its phase, with no other column read.
type IDPhase struct {
	ID    string
	Phase string
}

// AgentHealthRefCap caps the agent references returned per problem group by
// AggregateAgentHealth. The group's Count is always the true count.
const AgentHealthRefCap = 20

// AgentHealthAggregate holds pre-computed counts and short reference lists
// used by the health-summary endpoint. It avoids loading full agent records.
//
// Stalled agents are deliberately absent: stalls are routine and are not a
// health signal, so nothing here reads activity "stalled".
type AgentHealthAggregate struct {
	Total   int            // Total number of non-deleted agents
	ByPhase map[string]int // Count per lifecycle phase

	// Errored is the number of agents in phase error or halted, or with
	// activity crashed, each agent counted once. Stopped agents are excluded (a
	// crash survives the move to stopped), so Errored never exceeds
	// Considered.
	Errored int
	// Considered is the number of non-deleted agents not in phase stopped.
	Considered int

	// Problem groups. Each has a true count and at most AgentHealthRefCap
	// references, most recently updated first. Groups may overlap: an agent
	// in phase error with activity offline is in both ErrorPhase and Offline.
	ErrorPhase AgentProblemGroup // phase error or halted
	Crashed    AgentProblemGroup // activity crashed, phase not stopped
	Offline    AgentProblemGroup // activity offline (heartbeat timed out), phase not stopped

	// Per-broker counts, keyed by runtime broker ID.
	ByBroker map[string]AgentBrokerCounts
}

// AgentProblemGroup is one kind of agent problem: a true count plus capped
// references.
type AgentProblemGroup struct {
	Count int
	Refs  []AgentHealthRef
}

// AgentHealthRef identifies one agent in a problem group.
type AgentHealthRef struct {
	ID        string
	Name      string
	ProjectID string
	BrokerID  string
}

// AgentBrokerCounts holds per-broker agent tallies over non-deleted agents.
type AgentBrokerCounts struct {
	// Running is the number of agents in phase running.
	Running int
	// Attention is the number of agents needing attention: phase error or
	// halted, or activity crashed or offline outside phase stopped. Each
	// agent once.
	Attention int
}

// ContainerMissingPrecondition is the agent state a caller observed before
// the broker call that reported the container gone; see
// MarkAgentContainerMissingIfUnchanged.
type ContainerMissingPrecondition struct {
	// StateVersion is the observed Agent.StateVersion.
	StateVersion int64
	// RunID is the observed Agent.RunID ("" matches a row with no run ID).
	RunID string
}

// SSHHostKeyResult is the outcome of SetAgentSSHHostKey.
type SSHHostKeyResult int

const (
	// SSHHostKeyWritten: the key was recorded for the run.
	SSHHostKeyWritten SSHHostKeyResult = iota + 1
	// SSHHostKeyUnchanged: the same key was already recorded for the run.
	SSHHostKeyUnchanged
	// SSHHostKeyNotCurrentRun: the run is not current, or nothing was
	// recorded for it (for example a missing or deleted agent, or a delete
	// holding the row); nothing written.
	SSHHostKeyNotCurrentRun
	// SSHHostKeyAlreadySet: a different key is already recorded for the
	// run; it is kept and nothing is written.
	SSHHostKeyAlreadySet
)

// AgentStatusUpdate contains fields for status-only updates.
type AgentStatusUpdate struct {
	Phase           string            `json:"phase,omitempty"`
	Activity        string            `json:"activity,omitempty"`
	ToolName        string            `json:"toolName,omitempty"`
	Message         string            `json:"message,omitempty"`
	ConnectionState string            `json:"connectionState,omitempty"`
	ContainerStatus string            `json:"containerStatus,omitempty"`
	RuntimeState    string            `json:"runtimeState,omitempty"`
	TaskSummary     string            `json:"taskSummary,omitempty"`
	Heartbeat       bool              `json:"heartbeat,omitempty"`
	Metadata        map[string]string `json:"metadata,omitempty"`
	// LiveWork is the live work the container's heartbeat reports
	// (ptone/scion#7855); nil when there is none. It sets
	// last_live_process_at, and last_live_work_at when SuppressStall is set.
	LiveWork *LiveWork `json:"liveWork,omitempty"`
	// BackgroundWork is Tier 3 low-CPU background work reported on the
	// container's heartbeat (ptone/scion#9751). Carried separately from
	// LiveWork so older Hubs that lack runtime-tiered caps drop it as an
	// unknown JSON field. Subject to BackgroundLivenessCaps; never sets
	// last_live_work_at or un-stalls.
	BackgroundWork *LiveWork `json:"backgroundWork,omitempty"`
	// BackgroundLivenessCaps supplies the Hub's effective runtime-tiered
	// extension caps for BackgroundWork (ptone/scion#9751). Nil falls back
	// to the compiled defaults. Internal to the hub — json:"-".
	BackgroundLivenessCaps *BackgroundLivenessCaps `json:"-"`

	// Limits tracking (reported by sciontool)
	CurrentTurns      *int   `json:"currentTurns,omitempty"`
	CurrentModelCalls *int   `json:"currentModelCalls,omitempty"`
	StartedAt         string `json:"startedAt,omitempty"`

	// Startup provenance and warnings reported by sciontool on its initial
	// running status report (never on periodic heartbeats). Written only when
	// non-nil so omitted fields never clobber existing values.
	ReportedRuntime *AgentReportedRuntime `json:"reportedRuntime,omitempty"`
	StartupWarnings []string              `json:"startupWarnings,omitempty"`

	// Exit tracking
	ExitCode   *int   `json:"exitCode,omitempty"`
	ExitReason string `json:"exitReason,omitempty"`
	// ReadinessFailed / ReadinessReason are reported by sciontool when a
	// hook-mode harness does not reach SessionStart by ReadyDeadline
	// (ptone/scion#13099). Hub translates them into ActivityStalled +
	// StalledFromActivity + StallReason when the
	// lifecycle.session_start_stall_detection experiment is enabled.
	ReadinessFailed bool   `json:"readinessFailed,omitempty"`
	ReadinessReason string `json:"readinessReason,omitempty"`
	// StalledFromActivity and StallReason are Hub-authored fields for
	// transitioning an agent into ActivityStalled via UpdateAgentStatus
	// (e.g. session_start_timeout). Internal to the Hub — json:"-".
	StalledFromActivity string  `json:"-"`
	StallReason         *string `json:"-"`
	// ConfirmSession stamps session_confirmed_at = now on the locked row
	// (Hub-internal — json:"-").
	ConfirmSession bool `json:"-"`
	// ClearSessionConfirmed clears session_confirmed_at on the locked row
	// (Hub-internal — json:"-").
	ClearSessionConfirmed bool `json:"-"`
	// ClearExit, when true, clears ExitCode and ExitReason on this update —
	// independent of any phase-transition-gated clear, since a lifecycle
	// start/restart dispatch is a fresh generation of the agent regardless
	// of its current phase: an exit reason recorded against the agent's
	// prior generation (for example state.ExitReasonPreempted/ExitReasonEvicted,
	// which can be set on a still-running agent ahead of its pod actually
	// stopping) describes the old pod, not the one the start/restart is
	// bringing up. Internal to the lifecycle dispatch path — json:"-" so a
	// status report from an external caller (an agent, or a user with
	// update access) cannot set it through the wire API.
	ClearExit bool `json:"-"`
	// PreserveLastSeen, when true, skips stamping LastSeen = now on this
	// update so Hub-internal bookkeeping writes (such as beginStartDispatch's
	// provisional PhaseStarting write and startDispatch.rollback's Restore
	// write) do not fabricate a liveness observation on a legacy
	// Phase=running + ContainerStatus="created" + zero LastSeen row
	// (ptone/scion#2028 R1). Internal to the Hub — json:"-".
	PreserveLastSeen bool `json:"-"`
	// ClearMessageIf, when non-empty and Message is empty, clears the
	// agent's message only if it still equals this value. A lifecycle path
	// that set a transient notice uses it to retire that notice without
	// overwriting a newer message. Internal to the hub — json:"-".
	ClearMessageIf string `json:"-"`
	// ContainerStatusIf, when non-nil, makes the ContainerStatus write
	// conditional on the locked row's stored container_status equalling
	// *ContainerStatusIf (including when *ContainerStatusIf is ""). On
	// mismatch only ContainerStatus is skipped; the rest of the update still
	// applies and no error is returned (ptone/scion#11401). Internal to the
	// hub — json:"-".
	ContainerStatusIf *string `json:"-"`
	// RuntimeStateIf, when non-nil, makes the RuntimeState write conditional
	// on the locked row's stored runtime_state equalling *RuntimeStateIf
	// (including when *RuntimeStateIf is ""). On mismatch only RuntimeState is
	// skipped; the rest of the update still applies and no error is returned
	// (ptone/scion#11401). Internal to the hub — json:"-".
	RuntimeStateIf *string `json:"-"`
	// ClearActivity, when true and Activity is empty, explicitly clears
	// activity, tool_name, and stalled_from_activity regardless of phase
	// (e.g. reincarnation stopping or failure steps). Internal to the hub — json:"-".
	ClearActivity bool `json:"-"`
	// IfNotTerminalPhase, when true, drops phase/activity/message/exit mutations
	// if the locked row is already in a terminal phase (stopped, error, halted),
	// preserving a concurrent error or stop that landed while a create dispatch
	// was in flight. Internal to the hub — json:"-".
	IfNotTerminalPhase bool `json:"-"`
	// ClearTerminalRemnants, when true, applies the clear a stopped/error ->
	// running write gets whatever the stored phase is: the message (unless
	// Message is set on this update), the stalled marker, and the exit code
	// and reason. A lifecycle start, restart or wake brings up a new
	// generation of the agent, and its write after a successful dispatch
	// uses this (the HTTP start/restart final write; the wake's
	// post-dispatch starting write) because the row no longer reads
	// stopped/error by then: beginStartDispatch writes starting first, and a
	// heartbeat guarded during the dispatch may have stored the old
	// container's exit message. Internal to the hub — json:"-".
	ClearTerminalRemnants bool `json:"-"`
	// IfPhase, when non-empty, makes the update conditional: it applies only
	// if the stored phase equals IfPhase, checked on the row read inside the
	// update's transaction; otherwise UpdateAgentStatus returns
	// ErrPhaseMismatch and writes nothing. Internal to the hub — json:"-".
	IfPhase string `json:"-"`
	// IfRunID, when non-empty, makes the update conditional on the stored
	// run_id equalling IfRunID, checked on the row read inside the update's
	// transaction; otherwise UpdateAgentStatus returns ErrRunChanged and
	// writes nothing (ptone/scion#2550). A hub that records the result of a
	// stop dispatched for run X sets it to X, so the stop never marks a
	// newer run stopped. Internal to the hub — json:"-".
	IfRunID string `json:"-"`
	// IfIdleSuspendCommit, when non-nil, guards the post-stop status write of
	// an idle auto-suspend whose ClaimIdleSuspend already committed: the locked
	// row must not be soft-deleted, held by a deletion or reincarnation, or
	// claimed by a start, must still hold the exact unexpired
	// idle_suspend_claim_until timestamp recorded by ClaimIdleSuspend with
	// run_intent=stopped (not stop-queued), and must be in phase running,
	// stopping, stopped, or error (from container/runtime reports for the same
	// run); otherwise UpdateAgentStatus returns ErrIdleSuspendPrecondition and
	// writes nothing. Internal to the hub — json:"-".
	IfIdleSuspendCommit *time.Time `json:"-"`
	// IfIdleSuspendRecover, when non-nil, guards the sweep's recovery write of
	// an idle auto-suspend whose claim lease has expired without the commit
	// landing: the same row conditions as IfIdleSuspendCommit, but the exact
	// idle_suspend_claim_until must have expired on the store clock, and the
	// phase must be stopping, stopped or error (never running). The write clears
	// the claim. Otherwise ErrIdleSuspendPrecondition, nothing written.
	// Internal to the hub — json:"-".
	IfIdleSuspendRecover *time.Time `json:"-"`
	// RetainedActivity, when non-empty on a Phase=suspended update, supplies
	// the pre-stop retained activity (idle, completed or harness_error) to
	// preserve if a container or runtime shutdown report already transitioned
	// the row to stopped or error and cleared or replaced current.Activity
	// before the hub's post-stop status write ran. Internal to the hub —
	// json:"-".
	RetainedActivity string `json:"-"`
	// RetainedMessage, when non-empty on a Phase=suspended update, supplies
	// the pre-stop status message to preserve if a container or runtime
	// shutdown report overwrote current.Message with a generic shutdown
	// message ("Agent shutting down", "Agent stopped", "Session ended")
	// before the hub's post-stop status write ran. Internal to the hub —
	// json:"-".
	RetainedMessage string `json:"-"`
	// IfNoStartClaim, when true, makes the update conditional on no start
	// claim (or active idle-suspend claim) being held on the locked row;
	// otherwise UpdateAgentStatus returns ErrClaimPredicate and writes nothing.
	// Internal to the hub — json:"-".
	IfNoStartClaim bool `json:"-"`
	// IfNoActiveIdleClaim, when true, makes the update conditional on no
	// unexpired idle-suspend claim being held on the locked row (without
	// rejecting an unconfirmed start claim belonging to the run being stopped);
	// otherwise UpdateAgentStatus returns ErrClaimPredicate and writes nothing.
	// Internal to the hub — json:"-".
	IfNoActiveIdleClaim bool `json:"-"`
	// IfAutoWakeReason, when true, makes the update conditional on the stored
	// suspend_reason being an auto-waking reason (idle or stalled); otherwise
	// UpdateAgentStatus returns ErrPhaseMismatch and writes nothing. Internal
	// to the hub — json:"-".
	IfAutoWakeReason bool `json:"-"`
	// StartWrite marks a start's own post-dispatch status write. Its delete
	// guard uses the start-block rule (DeletionHoldsRow) instead of the
	// lease-aware active rule: a finalizing row holds even with its lease
	// expired (teardown already ran; only a retry or force moves it on), so
	// a start that landed after such a delete keeps the delete's phase, as
	// the hub's deleteWonAfterLanding check answers. A status report
	// (heartbeat) keeps the lease-aware rule. Internal to the hub — json:"-".
	StartWrite bool `json:"-"`
	// SkipContainerStatusIfDeleteHeld, when true, extends Guard 0c inside
	// UpdateAgentStatus to cover ContainerStatus using the full
	// DeletionHoldsRow rule (matching deletedOrDeleteHeld: soft-deleted,
	// live deleting lease, finalizing even with expired lease, or capture
	// hold). Set by replaceQueuedStop to close the TOCTOU window where a
	// delete commits between its pre-read and UpdateAgentStatus
	// (ptone/scion#3886). Internal to the hub — json:"-".
	SkipContainerStatusIfDeleteHeld bool `json:"-"`
	// GuardReincarnation marks an agent's own status report. When set, the
	// store re-checks the reincarnation guard (the hub's Guard 0b) on the
	// row read inside the update's transaction: while a reincarnation is in
	// flight (ReincarnationState is not none or failed), Phase, Activity,
	// ExitCode, ExitReason and Message are dropped, and the other fields
	// (ContainerStatus, heartbeat, ...) still apply. This covers a
	// reincarnation that starts after the hub read the agent. It is opt-in
	// because hub-internal writers, including the reincarnation worker,
	// must keep writing the phase. Internal to the hub — json:"-".
	GuardReincarnation bool `json:"-"`
	// ReportSource says which hub handler built this update from a report
	// about the agent's run: the broker heartbeat handler (runtime) or the
	// agent's own status endpoint (agent). Hub-internal writes leave it
	// empty. Only the handlers set it, never a request body (json:"-"):
	// the run check, suspended's and halted's stickiness, and the halt rule
	// read it, and only a runtime report can halt an agent.
	ReportSource StatusReportSource `json:"-"`
	// ReportRunID is the run a status report came from: the run of the
	// broker heartbeat's agent entry, or the run of the agent token that
	// sent a self-report. When it is non-empty and differs from the stored
	// run_id, the report describes an older (or unknown) run, and only the
	// last-seen and updated timestamps are written. Internal to the hub —
	// json:"-".
	ReportRunID string `json:"-"`
	// ReportAgentToken marks a self-report sent with an agent token (the
	// agent's own identity), as opposed to a user or service with update
	// access, whose reports carry no run either. With ReportRunID empty it
	// is a run-less agent token, and on a row that has a minted run
	// (RunIDUpdatedAt set) its status fields are dropped: a label-less or
	// pre-run agent cannot move the phase of a run it does not belong to.
	// Set only by the agent status handler, never from a body (json:"-").
	ReportAgentToken bool `json:"-"`
	// Restore marks a hub write that puts back a phase saved before a
	// failed start (the start dispatch's rollback). It is the only write
	// that may store phase halted directly; any other update carrying
	// Phase "halted" has its phase dropped, and the halt rule does not
	// apply to it. Internal to the hub — json:"-".
	Restore bool `json:"-"`
	// SuspendReason, when non-empty and the update writes phase suspended,
	// records why (state.SuspendReason). An empty value writes nothing, so
	// a report that merely repeats the suspended phase keeps the stored
	// reason. Leaving suspended clears it (entc.ClearSuspendReasonHook).
	// Internal to the hub — json:"-".
	SuspendReason string `json:"-"`
	// Result, when non-nil, is filled by a successful UpdateAgentStatus
	// with what the write did (see AgentStatusResult). The caller owns it;
	// it is left as it was on error. Internal to the hub — json:"-".
	Result *AgentStatusResult `json:"-"`
	// CapturePriorAgent, when true alongside Result != nil, populates
	// Result.PriorAgent with the locked row's pre-write snapshot (zero extra
	// store reads). Internal to the hub — json:"-".
	CapturePriorAgent bool `json:"-"`
}

// ProjectStore defines project-related persistence operations.
type ProjectStore interface {
	// CreateProject creates a new project record.
	// Returns ErrAlreadyExists if a project with the same slug exists.
	CreateProject(ctx context.Context, project *Project) error

	// GetProject retrieves a project by ID.
	// Returns ErrNotFound if the project doesn't exist.
	GetProject(ctx context.Context, id string) (*Project, error)

	// GetProjectBySlug retrieves a project by its slug.
	// Returns ErrNotFound if the project doesn't exist.
	GetProjectBySlug(ctx context.Context, slug string) (*Project, error)

	// GetProjectBySlugCaseInsensitive retrieves a project by its slug, ignoring case.
	// This is useful for matching projects without git remotes (like global projects).
	// Returns ErrNotFound if the project doesn't exist.
	GetProjectBySlugCaseInsensitive(ctx context.Context, slug string) (*Project, error)

	// GetProjectsByGitRemote returns all projects matching the normalized git remote URL.
	// Returns an empty slice (not error) if none found.
	GetProjectsByGitRemote(ctx context.Context, gitRemote string) ([]*Project, error)

	// NextAvailableSlug returns the next available slug given a base slug.
	// If baseSlug is available, it is returned as-is. Otherwise, serial
	// suffixes are tried: baseSlug-1, baseSlug-2, etc.
	NextAvailableSlug(ctx context.Context, baseSlug string) (string, error)

	// UpdateProject updates an existing project.
	//
	// UpdateProject never writes OwnerID: callers read, mutate and write the
	// whole row, so writing OwnerID would let a stale read undo a concurrent
	// ownership transfer (ptone/scion#2597). project.OwnerID is ignored on
	// input and, on success, refreshed from the stored row. Set OwnerID at
	// creation through CreateProject, or change it with SetProjectOwnerID.
	// Returns ErrNotFound if the project doesn't exist.
	UpdateProject(ctx context.Context, project *Project) error

	// SetProjectOwnerID updates only the project's OwnerID column, leaving
	// every other field untouched. It is the only store method that changes
	// OwnerID after creation; UpdateProject does not write it. Used by
	// ownership transfer so it cannot clobber fields written by a concurrent
	// full-row UpdateProject, nor be clobbered by one.
	// Returns ErrNotFound if the project doesn't exist.
	SetProjectOwnerID(ctx context.Context, projectID, ownerID string) error

	// UpdateProjectGitHubAppStatus updates only the project's GitHubAppStatus
	// column, leaving every other field (such as GitHubInstallationID,
	// GitRemote, GitHubPermissions, Annotations, and OwnerID) untouched so
	// concurrent admin unbinds or configuration changes cannot be reverted by
	// a status writer holding a stale project snapshot. Passing status == nil
	// clears the column.
	// Returns ErrNotFound if the project doesn't exist.
	UpdateProjectGitHubAppStatus(ctx context.Context, projectID string, status *GitHubAppProjectStatus) error

	// UpdateProjectGitHubExtraRepos is the sole full-list writer for the
	// project's github_extra_repos column (UpdateProject never writes it).
	// It performs a compare-and-set on expectedVersion (the SHA-256 hash of
	// the previously stored value from HashGitHubExtraRepos), returning the
	// new version hash on success, ErrVersionConflict on mismatch, or
	// ErrNotFound if the project does not exist.
	UpdateProjectGitHubExtraRepos(ctx context.Context, projectID string, expectedVersion string, repos []GitHubExtraRepo) (string, error)

	// MarkProjectGitHubExtraReposRemoved sets RemovedFromInstallationAt on any
	// stored extra-repo entry matching repos (case-insensitive) that is not
	// already flagged, in a single-column read-modify-write transaction. It
	// never deletes entries. Returns the count of newly flagged entries.
	MarkProjectGitHubExtraReposRemoved(ctx context.Context, projectID string, repos []string, removedAt time.Time) (int, error)

	// ClearProjectGitHubExtraReposRemoved clears RemovedFromInstallationAt on
	// any stored extra-repo entry matching repos (case-insensitive) that is
	// currently flagged, in a single-column read-modify-write transaction.
	// Returns the count of cleared entries.
	ClearProjectGitHubExtraReposRemoved(ctx context.Context, projectID string, repos []string) (int, error)

	// DeleteProject removes a project by ID.
	// It does not deactivate the delegation edges or service-account
	// assignments of the project's agents, which have no foreign key to the
	// agents. A caller must deactivate any that exist first, in the same
	// transaction; callers are limited to the allowlist of
	// hack/check-store-delete-callers.sh.
	// Returns ErrNotFound if the project doesn't exist.
	DeleteProject(ctx context.Context, id string) error

	// ListProjects returns projects matching the filter criteria.
	ListProjects(ctx context.Context, filter ProjectFilter, opts ListOptions) (*ListResult[Project], error)

	// ListProjectSummaries returns the same projects, in the same order and
	// with the same pagination, as ListProjects for the same filter and
	// options, but only with persisted columns: the computed fields
	// (AgentCount, ActiveBrokerCount, ProjectType) are left zero. It costs
	// no per-project queries, so callers that need only identity, naming,
	// annotations and authorization inputs should prefer it.
	ListProjectSummaries(ctx context.Context, filter ProjectFilter, opts ListOptions) (*ListResult[Project], error)

	// LockProjectForMembership acquires a project-scoped serialization lock
	// for membership mutations. On PostgreSQL this executes SELECT ... FOR
	// UPDATE on the project row, serializing concurrent membership
	// transactions for the same project. On SQLite this is a plain read
	// (SQLite already serializes writes at the database level).
	//
	// Must be called inside a transaction (WithTx) before any membership
	// reads or writes. Returns ErrNotFound if the project does not exist.
	LockProjectForMembership(ctx context.Context, projectID string) error

	// LockProjectAgents locks every agent row of the project (soft-deleted
	// ones included) in ascending agent-ID order. On PostgreSQL this is
	// SELECT ... FOR UPDATE ordered by ID; on SQLite it is a plain read.
	//
	// Must be called inside a transaction (WithTx). Call it before deleting
	// any group membership that may belong to one of the project's agents
	// (for example a project-scoped group), so the transaction locks agent
	// rows before membership rows, in ID order, like every other path that
	// deletes agent memberships. Not finding any agents is not an error.
	LockProjectAgents(ctx context.Context, projectID string) error

	// GetProjectForUpdate reads a project row under a FOR UPDATE row lock
	// (on PostgreSQL; single-writer pool on SQLite) inside the caller's
	// transaction.
	GetProjectForUpdate(ctx context.Context, id string) (*Project, error)

	// UpdateProjectMessagingPolicy updates only the cross-project inbound
	// policy and its revision using optimistic concurrency. The
	// expectedRevision must match the current revision; returns
	// ErrRevisionConflict on mismatch. This is the only path that may change
	// the policy; generic UpdateProject must NOT update these fields.
	UpdateProjectMessagingPolicy(ctx context.Context, projectID string, inbound string, expectedRevision int64) (*Project, error)

	// UpdateProjectSettings atomically updates a project's annotations and
	// increments its settings_revision counter. When expectedRevision is non-nil,
	// the update succeeds only if the stored settings_revision matches
	// *expectedRevision; otherwise ErrRevisionConflict is returned.
	UpdateProjectSettings(ctx context.Context, projectID string, annotations map[string]string, expectedRevision *int64) (*Project, error)

	// GetProjectSystemOneInstances returns the sorted, deduplicated list of
	// System One hub instance names allowed for projectID (empty by default on
	// every hub, hosted and workstation; ptone/scion#8045 D1). Returns
	// ErrNotFound if the project does not exist.
	GetProjectSystemOneInstances(ctx context.Context, projectID string) ([]string, error)

	// SetProjectSystemOneInstances atomically replaces the project's System One
	// instance allowlist with a validated, deduplicated, sorted slice of
	// instance names (capped at MaxProjectSystemOneInstances). Returns the
	// previous and stored slices, ErrInvalidInput /
	// ErrSystemOneAllowlistLimitExceeded on invalid input, or ErrNotFound if the
	// project does not exist.
	SetProjectSystemOneInstances(ctx context.Context, projectID string, instances []string) (before []string, after []string, err error)

	// AddProjectSystemOneInstance atomically adds instanceName to the project's
	// System One instance allowlist (idempotent, capped at
	// MaxProjectSystemOneInstances). Returns the previous and updated sorted
	// lists, ErrInvalidInput / ErrSystemOneAllowlistLimitExceeded on invalid
	// input, or ErrNotFound if the project does not exist.
	AddProjectSystemOneInstance(ctx context.Context, projectID string, instanceName string) (before []string, after []string, err error)

	// RemoveProjectSystemOneInstance atomically removes instanceName from the
	// project's System One instance allowlist (idempotent). Returns the previous
	// and updated sorted lists, ErrInvalidInput on an invalid name, or
	// ErrNotFound if the project does not exist.
	RemoveProjectSystemOneInstance(ctx context.Context, projectID string, instanceName string) (before []string, after []string, err error)
}

// MaxProjectSystemOneInstances is the maximum number of hub System One instance
// names allowed in a single project's allowlist.
const MaxProjectSystemOneInstances = 64

// ProjectFilter defines criteria for filtering projects.
type ProjectFilter struct {
	OwnerID              string
	GitRemotePrefix      string
	GitRemote            string // Filter by exact git remote (case-sensitive)
	GitHubInstallationID *int64 // Filter by associated GitHub App installation ID
	BrokerID             string // Filter by contributing broker
	Name                 string // Filter by exact name (case-insensitive)
	Slug                 string // Filter by exact slug (case-insensitive)
	Search               string // Substring match on name and slug (case-insensitive)

	// MemberOrOwnerIDs, when non-empty, restricts results to projects whose ID
	// is in this set OR whose owner_id matches OwnerID. OwnerID and this
	// field are combined with OR (not AND) when both are set.
	MemberOrOwnerIDs []string

	// MemberProjectIDs, when non-empty, restricts results to projects whose ID
	// is in this set. Unlike MemberOrOwnerIDs, this is NOT combined with
	// OwnerID — it filters strictly by project ID membership.
	MemberProjectIDs []string

	// ExcludeOwnerID, when non-empty, excludes projects whose owner_id matches
	// this value. Used with MemberProjectIDs to return "shared" projects (member
	// but not owner).
	ExcludeOwnerID string

	// IsTemplate, when non-nil, restricts results to template projects
	// (true) or non-template projects (false). Template projects carry the
	// scion.io/template: "true" label.
	IsTemplate *bool

	// AuthorizedProjectIDs, when non-nil, restricts results to projects whose
	// ID is in this set. This is used by scope-aware list authorization to push
	// the resolved ScopeSet into the SQL query so pagination and totals reflect
	// only the authorized set. A nil value means no authorization filtering
	// (caller has admin view or filtering is handled elsewhere). An empty non-nil
	// slice means no projects are authorized — the query returns zero results.
	AuthorizedProjectIDs []string

	// ExcludedProjectIDs, when non-nil, excludes projects whose ID is in this
	// set from the result. RS2: used when a system-wide admin has project-scoped
	// constraints that block the list permission for specific projects. The
	// exclusion composes by intersection with all other filters (including
	// AuthorizedProjectIDs). An empty or nil slice means no exclusions.
	ExcludedProjectIDs []string
}

// RuntimeBrokerStore defines runtime broker persistence operations.
type RuntimeBrokerStore interface {
	// CreateRuntimeBroker creates a new runtime broker record.
	CreateRuntimeBroker(ctx context.Context, broker *RuntimeBroker) error

	// CreateRuntimeBrokerClearingCredentials creates a new runtime broker
	// record and, in the same transaction, deletes any broker secret and join
	// token stored for its ID, so a row created with an ID an earlier row had
	// starts without that row's credential. Used where the ID is fixed or
	// supplied by the caller (plugin, co-located, flat and registered
	// brokers).
	CreateRuntimeBrokerClearingCredentials(ctx context.Context, broker *RuntimeBroker) error

	// GetRuntimeBroker retrieves a runtime broker by ID.
	// Returns ErrNotFound if the broker doesn't exist.
	GetRuntimeBroker(ctx context.Context, id string) (*RuntimeBroker, error)

	// GetRuntimeBrokerByName retrieves a runtime broker by its name (case-insensitive).
	// This is used to prevent duplicate brokers with the same name.
	// Returns ErrNotFound if the broker doesn't exist.
	GetRuntimeBrokerByName(ctx context.Context, name string) (*RuntimeBroker, error)

	// GetLegacyRuntimeBrokerByName is GetRuntimeBrokerByName restricted to
	// legacy rows (no stored runtime target). When several legacy rows
	// match it returns the oldest by creation time. ErrNotFound when none.
	GetLegacyRuntimeBrokerByName(ctx context.Context, name string) (*RuntimeBroker, error)

	// SetRuntimeBrokerTarget updates a flat Runtime Broker's target display
	// name. It never converts a legacy row (ErrRuntimeBrokerNotFlat) and
	// never changes a stored target ID or type (ErrRuntimeTargetChanged).
	SetRuntimeBrokerTarget(ctx context.Context, brokerID string, desc api.RuntimeTargetDescriptor) (*RuntimeBroker, error)

	// SetRuntimeBrokerPresentation stores a flat Runtime Broker's reported
	// presentation with one conditional, fenced update. The row must be
	// flat (ErrRuntimeBrokerNotFlat) with runtime target ID targetID and
	// type p.Target.Type (otherwise ErrRuntimeTargetChanged, wrapped with
	// the reported and stored values), and the fence must advance: no stored
	// epoch, a lower stored epoch, the same epoch with a lower stored seq,
	// or a stored fence older than PresentationFenceRecovery before
	// observedAt. Otherwise nothing is written (PresentationStale). When
	// hash differs from the stored hash it writes p, hash, the fence and
	// observed-at (PresentationWritten); when it is equal it writes only the
	// fence, plus observed-at when older than PresentationObservedRefresh
	// (PresentationConfirmed). Both set the fence time to observedAt. hash
	// is computed by the caller (the Hub) over p, never taken from the
	// broker. p must not be nil.
	SetRuntimeBrokerPresentation(ctx context.Context, brokerID, targetID string, p *api.RuntimeTargetPresentation, hash string, epoch, seq int64, observedAt time.Time) (PresentationOutcome, error)

	// SetRuntimeBrokerConversionPlan stores a legacy Runtime Broker's
	// reported conversion plan with one conditional update bound to the
	// row and to its having no runtime target. A flat row is refused
	// (ErrRuntimeBrokerNotLegacy). When hash differs from the stored hash
	// it writes p, hash and observed-at (PresentationWritten); when it is
	// equal it writes only observed-at, and only when that is older than
	// PresentationObservedRefresh (PresentationConfirmed). hash is computed
	// by the caller (the Hub) over p. p must not be nil.
	SetRuntimeBrokerConversionPlan(ctx context.Context, brokerID string, p *api.ConversionPlanPresentation, hash string, observedAt time.Time) (PresentationOutcome, error)

	// UpdateRuntimeBroker updates an existing runtime broker.
	// Callers doing partial read-modify-writes should use PatchRuntimeBroker
	// (or RefreshRuntimeBrokerState for heartbeats) so concurrent writers are
	// not overwritten with a stale full-row snapshot.
	// Returns ErrNotFound if the broker doesn't exist.
	UpdateRuntimeBroker(ctx context.Context, broker *RuntimeBroker) error

	// PatchRuntimeBroker applies a column-scoped update to an existing runtime
	// broker using a lock_version compare-and-set loop. Only columns specified
	// in patch are written; every other column preserves concurrent writes.
	// Returns ErrNotFound if the broker doesn't exist and ErrVersionConflict
	// when retries are exhausted.
	PatchRuntimeBroker(ctx context.Context, id string, patch RuntimeBrokerFieldUpdate) error

	// RefreshRuntimeBrokerState is the heartbeat's write. It reads the
	// broker, calls refresh on that copy and, when refresh reports a
	// change, writes only Capabilities, WorkspaceStorage, DefaultProfile,
	// Health, Profiles and Version (the broker's build token), as a
	// compare-and-set on the row's lock version. A concurrent write
	// between the read and the write makes it retry with a fresh read, so
	// refresh may run more than once and must change only those fields;
	// changes it makes to any other field are not stored.
	// Every other column keeps whatever a concurrent writer stored. On a
	// flat row Profiles and DefaultProfile are stored empty, as
	// UpdateRuntimeBroker does. Returns ErrNotFound if the broker doesn't
	// exist and ErrVersionConflict when the retries run out.
	RefreshRuntimeBrokerState(ctx context.Context, id string, refresh func(broker *RuntimeBroker) (changed bool)) error

	// SetRuntimeBrokerCreatedByIfEmpty atomically sets created_by on a runtime
	// broker, but only if the row's created_by is currently empty. Returns
	// applied=false (not an error) when the row already has a non-empty
	// created_by, or when the row does not exist — both are safe no-ops for
	// an idempotent, never-overwrite backfill of legacy ownerless records.
	//
	// This is intentionally separate from UpdateRuntimeBroker, which never
	// touches created_by at all: ownership must not become settable through
	// the same path a broker uses to update its own heartbeat, status, or
	// capabilities.
	SetRuntimeBrokerCreatedByIfEmpty(ctx context.Context, id, createdBy string) (applied bool, err error)

	// SetRuntimeBrokerAdminManaged sets admin_managed on a runtime broker as a
	// compare-and-set on lock_version and returns the value it replaced (read
	// and written atomically). UpdateRuntimeBroker never writes admin_managed:
	// only CreateRuntimeBroker (at creation) and this dedicated writer change
	// it, so a concurrent whole-row write-back cannot overwrite an admin's
	// approval or revocation. Returns ErrNotFound if the broker doesn't exist.
	SetRuntimeBrokerAdminManaged(ctx context.Context, id string, adminManaged bool) (prev bool, err error)

	// SetRuntimeBrokerGCPHostIfUnset writes the GCP host service account and
	// project together, with source, but only while the stored email and
	// project are both empty and the source is not GCPHostSourceAdmin.
	// Returns applied=false (not an error) otherwise, or when the row does
	// not exist. Registration uses it to fill the pair.
	SetRuntimeBrokerGCPHostIfUnset(ctx context.Context, id, email, project, source string) (applied bool, err error)

	// SetRuntimeBrokerGCPHostDetected writes the GCP host pair with source
	// GCPHostSourceDetected unless the stored source is GCPHostSourceAdmin.
	// Returns applied=false (not an error) otherwise, or when the row does
	// not exist. Only the co-located server's metadata detection uses it.
	SetRuntimeBrokerGCPHostDetected(ctx context.Context, id, email, project string) (applied bool, err error)

	// SetRuntimeBrokerGCPHost writes the GCP host pair unconditionally (empty
	// values clear) and sets the source to GCPHostSourceAdmin. It returns the
	// values it replaced (read and written atomically). It is for test
	// fixtures and maintenance only: a request path must not use it, and
	// writes the pair through SetRuntimeBrokerGCPHostIfPrior (update API) or
	// SetRuntimeBrokerGCPHostIfUnset (registration), so that the pair is
	// written only over the value its permission decision was made against.
	// Returns ErrNotFound if the broker doesn't exist.
	SetRuntimeBrokerGCPHost(ctx context.Context, id, email, project string) (prev GCPHostSetting, err error)

	// SetRuntimeBrokerGCPHostIfPrior is SetRuntimeBrokerGCPHost with a
	// precondition: it writes only while the stored pair is
	// priorEmail/priorProject (the email compared ignoring letter case),
	// checked in the same compare-and-set as the write. It returns the
	// values it replaced and applied=true, or the stored values and
	// applied=false (not an error) when the stored pair differs. The update
	// API uses it so that a pair is written only over the value its
	// permission decision was made against. Returns ErrNotFound if the
	// broker doesn't exist.
	SetRuntimeBrokerGCPHostIfPrior(ctx context.Context, id, priorEmail, priorProject, email, project string) (prev GCPHostSetting, applied bool, err error)

	// SetRuntimeBrokerGCPHostSource sets only the GCP host source, leaving
	// the pair unchanged, and returns the values it replaced. The update API
	// uses it to hand the pair back to registration and detection (source
	// ""). Returns ErrNotFound if the broker doesn't exist.
	SetRuntimeBrokerGCPHostSource(ctx context.Context, id, source string) (prev GCPHostSetting, err error)

	// RecordRuntimeBrokerHostObservation stores the latest host identity
	// observation of a co-located broker. Returns ErrNotFound if the broker
	// doesn't exist. UpdateRuntimeBroker never writes these columns.
	RecordRuntimeBrokerHostObservation(ctx context.Context, id string, obs HostIdentityObservation) error

	// DeleteRuntimeBroker removes a runtime broker by ID.
	// Returns ErrNotFound if the broker doesn't exist.
	DeleteRuntimeBroker(ctx context.Context, id string) error

	// ListRuntimeBrokers returns runtime brokers matching the filter criteria.
	ListRuntimeBrokers(ctx context.Context, filter RuntimeBrokerFilter, opts ListOptions) (*ListResult[RuntimeBroker], error)

	// FindEmbeddedBroker returns the single embedded broker if exactly one
	// exists, or nil if zero or multiple embedded brokers are found (ambiguous).
	// "Embedded" means the broker's labels contain {"scion.io/broker-role": "embedded"}.
	// Used to recover the legacy broker ID from DB when settings are lost;
	// rows with a stored runtime target (flat Runtime Brokers) and rows with
	// a recorded owner (CreatedBy) are never candidates.
	FindEmbeddedBroker(ctx context.Context) (*RuntimeBroker, error)

	// UpdateRuntimeBrokerHeartbeat updates the last heartbeat and status.
	UpdateRuntimeBrokerHeartbeat(ctx context.Context, id string, status string) error

	// ClaimRuntimeBrokerConnection records this hub instance as the owner of the
	// broker's live control-channel socket. The newest connection wins
	// (unconditional claim): it sets connected_hub_id/connected_session_id/
	// connected_at and, in the same write, bumps status to online and refreshes
	// last_heartbeat.
	ClaimRuntimeBrokerConnection(ctx context.Context, brokerID, hubInstanceID, sessionID string) error

	// ReleaseRuntimeBrokerConnection clears the broker's affinity ONLY IF it still
	// names (hubInstanceID, sessionID) — a compare-and-clear. It returns
	// cleared=true when this caller owned the affinity and it was cleared; it
	// returns cleared=false (a no-op) when affinity has already moved to another
	// hub/session, in which case the caller MUST NOT stamp the broker offline.
	// It does not change status (the caller decides offline based on cleared).
	ReleaseRuntimeBrokerConnection(ctx context.Context, brokerID, hubInstanceID, sessionID string) (cleared bool, err error)

	// ReleaseAndMarkBrokerOffline atomically clears broker affinity AND stamps
	// status=offline, ONLY IF affinity still names (hubInstanceID, sessionID).
	// This prevents a stale disconnect callback from clobbering a concurrent
	// reconnect's online status — the session check and the offline stamp happen
	// in the same CAS write with no TOCTOU window.
	// Returns cleared=true when affinity matched and the broker was stamped offline.
	// Returns cleared=false (no-op) when affinity has already moved.
	ReleaseAndMarkBrokerOffline(ctx context.Context, brokerID, hubInstanceID, sessionID string) (cleared bool, err error)

	// ReapStaleBrokerAffinity clears connected_hub_id/connected_session_id/
	// connected_at for brokers whose last_heartbeat is older than staleBefore
	// and whose connected_hub_id is not NULL (i.e. they still claim affinity).
	// Returns the number of rows cleared. Does not change broker status.
	ReapStaleBrokerAffinity(ctx context.Context, staleBefore time.Time) (cleared int, err error)

	// MarkBrokerOffline sets a broker's status to offline. This is used during
	// startup repair to ensure stale broker records that were never properly
	// shut down are explicitly marked offline. Returns ErrNotFound if the
	// broker doesn't exist. No-op if the broker is already offline.
	MarkBrokerOffline(ctx context.Context, brokerID string) error

	// MarkStaleBrokersOffline sets status=offline for brokers whose
	// last_heartbeat is older than threshold and whose status is not already
	// offline. Returns the IDs of affected brokers for event publishing.
	MarkStaleBrokersOffline(ctx context.Context, threshold time.Time) ([]string, error)
}

// RuntimeBrokerFilter defines criteria for filtering runtime brokers.
type RuntimeBrokerFilter struct {
	Status      string
	ProjectID   string
	Name        string // Exact match on broker name (case-insensitive)
	AutoProvide *bool  // Filter by auto-provide flag (nil = no filter)
}

// BrokerDispatchStore defines persistence for the durable broker-dispatch intent
// table and the message dispatch-state CAS helpers (multi-node command dispatch).
type BrokerDispatchStore interface {
	// InsertBrokerDispatch persists a new dispatch intent (state defaults pending).
	InsertBrokerDispatch(ctx context.Context, d *BrokerDispatch) error

	// ClaimBrokerDispatch CAS-transitions a dispatch pending->in_progress for the
	// given hub instance. Returns claimed=false if it was not pending (so exactly
	// one node executes a given intent).
	ClaimBrokerDispatch(ctx context.Context, id, hubInstanceID string) (claimed bool, err error)

	// CompleteBrokerDispatch marks a dispatch done with an optional result JSON.
	CompleteBrokerDispatch(ctx context.Context, id, result string) error

	// FailBrokerDispatch marks a dispatch failed, records the error, bumps
	// attempts, and records result (when non-empty) in the same update. On a
	// failed row, result carries the typed failure envelope for the
	// originating node: the broker's HTTP error answer (brokerError), the
	// env requirements a finalize still lacks (envStillMissing), and/or the
	// hub sentinel errors it failed with (hubErrors).
	FailBrokerDispatch(ctx context.Context, id, errMsg, result string) error

	// GetBrokerDispatch returns a single dispatch row by ID (used by the
	// originator to read the result after the owner completes it).
	GetBrokerDispatch(ctx context.Context, id string) (*BrokerDispatch, error)

	// ListPendingDispatch returns pending intents for a broker (drain query).
	ListPendingDispatch(ctx context.Context, brokerID string) ([]BrokerDispatch, error)

	// HasOutstandingBrokerDispatch reports whether agentID has a dispatch
	// intent for op that is still pending or in_progress (design
	// ptone/scion#2483 §2.1 deleteBlocksStart). Served by the
	// (agent_id, op, state) index.
	HasOutstandingBrokerDispatch(ctx context.Context, agentID, op string) (bool, error)

	// HasCompletedBrokerDispatchSince reports whether agentID has a dispatch
	// intent for op that reached done at or after since (by updated_at).
	// Used only by the delete engine's classification step.
	HasCompletedBrokerDispatchSince(ctx context.Context, agentID, op string, since time.Time) (bool, error)

	// MarkMessageDispatched CAS-flips a message pending->dispatched (dedupes drains).
	MarkMessageDispatched(ctx context.Context, id string) (dispatched bool, err error)

	// MarkMessageDelivered CAS-flips a pending or dispatched message to
	// delivered when the runtime broker confirms session injection succeeded,
	// setting delivered_at and (when non-empty) delivery_outcome in the same
	// UPDATE. Terminal or conduit-bound states (failed, delivered, deferred,
	// no_recipient, delivering, partial, awaiting_session) are never
	// overwritten. It reports whether this call made the transition.
	MarkMessageDelivered(ctx context.Context, id string, outcome string) (bool, error)

	// MarkMessageUnconfirmed CAS-flips a pending or dispatched message to
	// partial with the stored delivery_outcome JSON when verified delivery
	// exhausted retries without confirmation (design §3.2 W2).
	MarkMessageUnconfirmed(ctx context.Context, id string, outcome string) (bool, error)

	// MarkMessageFailed sets a message's dispatch_state to "failed" with a
	// reason. Terminal rows (failed, delivered, deferred, no_recipient,
	// not_applicable) are left alone; a delivering row also gets the stored
	// outcome DeliveryOutcomeUnknownPartial.
	MarkMessageFailed(ctx context.Context, id string, reason string) error

	// FailUndeliveredMessage is MarkMessageFailed for a broker's async
	// failure report: only a pending, dispatched, delivering or partial row
	// is failed, in one conditional write. It reports whether this call
	// made the transition; a failure notice is sent only then.
	FailUndeliveredMessage(ctx context.Context, id string, reason string) (bool, error)

	// ResetFailedMessageForRetry CAS-flips a failed message (with no bound
	// conduit delivery_id) back to dispatched and clears dispatch_failure_reason
	// and delivery_outcome so a retried action-response delivery can be
	// confirmed via MarkMessageDelivered or queued behind an active delivery
	// hold via PrepareOrHoldMessage. Returns true when the row transitioned.
	ResetFailedMessageForRetry(ctx context.Context, id string) (bool, error)

	// BindMessageDelivery binds the rows messageIDs, all addressed to agent
	// recipientID, to one deliver-message flush deliveryID in one
	// transaction (design v2.22 §2.6): every row in a bindable state moves
	// to delivering with delivery_id and delivering_at = now, or nothing
	// changes. A same-id call while the rows are delivering is DeliveryInFlight (another call owns the delivery), a same-id call on final
	// rows DeliveryReplay; anything else is DeliveryConflict. A missing row,
	// or one addressed to another agent, is store.ErrNotFound.
	BindMessageDelivery(ctx context.Context, recipientID, deliveryID string, messageIDs []string, now time.Time) (DeliveryBind, error)

	// UnbindMessageDelivery moves the rows still delivering under
	// deliveryID back to dispatched (compare-and-set on the id), after the
	// hub's own call proved nothing was pasted. Rows in any other state are
	// left alone.
	UnbindMessageDelivery(ctx context.Context, deliveryID string, messageIDs []string) error

	// FinishMessageDelivery moves the rows still delivering under
	// deliveryID to state (delivered or partial) and stores outcome
	// (compare-and-set on delivering and the id, so a late answer never
	// overwrites the stale sweep). It returns the number of rows changed.
	FinishMessageDelivery(ctx context.Context, deliveryID string, messageIDs []string, state, outcome string) (int, error)

	// SweepStaleDeliveries moves rows left delivering since before cutoff
	// to partial with outcome (a hub restart mid-delivery). They are never
	// moved back to dispatched or re-driven. It returns the rows changed.
	SweepStaleDeliveries(ctx context.Context, cutoff time.Time, outcome string) (int, error)

	// ReapStuckDispatch re-drives or fails in_progress dispatches that have gone
	// stale (updated_at < stuckBefore). Dispatches with attempts < maxAttempts
	// are reset to pending (re-driven); those at or above the limit are failed.
	// Returns counts of re-driven and failed rows.
	ReapStuckDispatch(ctx context.Context, stuckBefore time.Time, maxAttempts int) (requeued, failed int, err error)

	// ReapExpiredPendingDispatch fails and scrubs pending create-family
	// dispatches (create, create_with_gather, finalize_env, provision,
	// reprovision — the ops that carry HomeFiles or creation args) that have
	// never been claimed past staleBefore (updated_at < staleBefore) or past
	// their deadline_at (currently unset by production writers; kept for parity
	// with ReapStuckDispatch), so serialized args cannot linger indefinitely in
	// the database. Lifecycle control ops (stop, start, restart, delete, …)
	// queued for an offline broker are never expired here. Returns the number
	// of rows transitioned to failed.
	ReapExpiredPendingDispatch(ctx context.Context, staleBefore time.Time) (int, error)

	// CountBrokerDispatchHealth counts broker_dispatch rows for the health
	// summary: stuck = state in_progress with updated_at < stuckBefore (the
	// reaper's staleness test, without its deadline arm); failed = state
	// failed with updated_at >= failedSince. Both are store-backed, so every
	// hub replica reports the same numbers.
	CountBrokerDispatchHealth(ctx context.Context, stuckBefore, failedSince time.Time) (stuck, failed int, err error)

	// PurgeTerminalBrokerDispatches deletes up to limit terminal
	// broker_dispatch rows (state in done, failed) whose updated_at is before
	// the given cutoff, oldest updated_at first. Pending and in_progress rows
	// are never deleted.
	PurgeTerminalBrokerDispatches(ctx context.Context, before time.Time, limit int) (int, error)

	// CountStuckPendingMessages returns the number of messages still in
	// dispatch_state='pending' whose created timestamp is before the given
	// cutoff. Used by the stuck-message sweep (B5-2) to surface messages that
	// have not been dispatched within the expected window.
	CountStuckPendingMessages(ctx context.Context, before time.Time) (int, error)

	// ListStuckPendingMessageIDs returns the IDs of up to limit messages that
	// CountStuckPendingMessages counts, oldest first, so the sweep can name
	// them in its log line (ptone/scion#4827). A non-positive limit returns
	// no IDs.
	ListStuckPendingMessageIDs(ctx context.Context, before time.Time, limit int) ([]string, error)

	// ExpireStuckPendingMessages transitions messages stuck in pending state
	// past the given cutoff to failed, recording the reason. Returns the
	// number of messages expired.
	ExpireStuckPendingMessages(ctx context.Context, before time.Time, reason string) (int, error)

	// FailPendingMessagesWithMissingRecipient transitions pending messages to
	// failed early, without waiting for ExpireStuckPendingMessages' TTL, when
	// their recipient agent has been deleted (soft- or hard-deleted) and can
	// therefore never accept delivery. Returns the number of messages failed.
	FailPendingMessagesWithMissingRecipient(ctx context.Context, reason string) (int, error)

	// ExpireAndListStuckPendingMessages does what ExpireStuckPendingMessages
	// does for at most one page of the oldest rows (entadapter's
	// expirePageSize; later calls expire the rest) and returns the rows it
	// expired, oldest first, so the sweep can name them in its log line
	// (ptone/scion#5211). It runs in one transaction, and a row is returned
	// only if this call changed it from pending to failed. A row dispatched
	// concurrently is neither expired nor returned.
	ExpireAndListStuckPendingMessages(ctx context.Context, before time.Time, reason string) ([]ExpiredPendingMessage, error)

	// BackfillNonAgentDispatchState repairs non-agent-recipient rows left
	// "pending", or "failed" with reason == expiredReason, by the pre-fix
	// nc-promote-busy bug (a storeMsg persisted without stamping
	// DispatchState). The exact complement of ExpireStuckPendingMessages'
	// and ChatRetentionStore.SelectFailedMessages' agent-only scoping: only
	// an agent recipient is ever legitimately in either state. Returns the
	// number repaired.
	BackfillNonAgentDispatchState(ctx context.Context, expiredReason string) (int, error)
}

// MessageHoldStore defines persistence operations for hold-until-session
// re-drive of conduit-delivered messages (ptone/scion#7881). Kept as its own
// sub-interface (implemented by BrokerDispatchStore) so test doubles of
// BrokerDispatchStore alone do not need to stub hold methods.
type MessageHoldStore interface {
	// UnbindMessageDeliveryWithProof moves rows still delivering under
	// deliveryID back to dispatched (compare-and-set on delivering and
	// deliveryID). When notReached is non-empty (store.MessageNotReachedNoSession),
	// it stamps not_reached and not_reached_at (on the database clock) in the
	// same conditional write.
	UnbindMessageDeliveryWithProof(ctx context.Context, deliveryID string, messageIDs []string, notReached string) error

	// PrepareOrHoldMessage runs before broker dispatch for conduit-delivered
	// agents (and for non-conduit sends when an agent delivery hold marker is
	// present): in one transaction under the target agent's row lock it captures
	// the agent's current run_id into hold_launch_id on messageID, and if the
	// agent currently has a hold marker (agent_delivery_holds) and is eligible
	// for holding, enforces maxBufferAge (returning ErrMessageHoldAgeExceeded
	// when marker.created + maxBufferAge <= now) and maxHeld (returning
	// ErrMessageHoldCapReached when heldCount >= maxHeld), then transitions the
	// row to awaiting_session with hold_until clamped to marker.created +
	// maxBufferAge and updates held_count. queueMode selects whether to queue
	// behind any active hold (HoldQueueModeAny, Conduit path) or only behind
	// ready holds and active zero-count drains (HoldQueueModeReadyOnly,
	// non-Conduit path).
	PrepareOrHoldMessage(ctx context.Context, agentID, messageID string, maxHeld int, queueMode HoldQueueMode, maxBufferAge time.Duration) (PrepareOrHoldResult, error)

	// PrepareAppDispatch atomically inspects agentID under lockAgentForHold
	// followed by lockHoldMarker in a single transaction, checking exact
	// project match (when projectID != ""), running/ready state, live run,
	// idle suspension, governance AgentHold, active delivery holds, active
	// redrive drains, and earlier held chat messages. It never reads or
	// modifies chat message rows or clears hold markers.
	PrepareAppDispatch(ctx context.Context, agentID, projectID string) (PrepareAppDispatchResult, error)

	// HoldMessageAwaitingSession atomically evaluates the hold preconditions
	// for a broker awaiting_session report and, when all hold, consumes and
	// clears the single-use no_session proof stamp, moves the row from
	// dispatched to awaiting_session with hold_until = COALESCE(hold_until,
	// now + HoldTTL) (database clock), and creates or updates the agent's hold
	// marker in the same transaction.
	HoldMessageAwaitingSession(ctx context.Context, p HoldMessageParams) (bool, error)

	// ClaimHeldMessages atomically claims up to limit unexpired rows in
	// awaiting_session for agentID, ordered by (created, id), transitioning
	// each claimed row to dispatched (keeping hold_until and hold_launch_id;
	// the single-use proof stamp was already consumed on entry to
	// awaiting_session) and syncing or deleting the agent's hold marker in the
	// same transaction. When an active re-drive lease is held on agentID's
	// marker, only the lease owner (passed via WithRedriveLeaseOwner) may
	// claim rows. When holdKinds is non-empty, only rows whose hold_kind
	// matches one of holdKinds ("" matches SQL NULL / session holds) are
	// claimed.
	ClaimHeldMessages(ctx context.Context, agentID string, limit int, holdKinds ...string) ([]Message, error)

	// AcquireAgentRedriveLease acquires or re-enters an exclusive cross-replica
	// re-drive lease (claim_owner, claim_until) on agentID's agent_delivery_holds
	// marker for ttl on the database clock. Returns (false, nil) when no hold
	// marker exists or another owner holds an unexpired lease.
	AcquireAgentRedriveLease(ctx context.Context, agentID, ownerID string, ttl time.Duration) (bool, error)

	// RenewAgentRedriveLease extends an active re-drive lease owned by ownerID
	// for ttl on the database clock. Returns (false, nil) when the marker no
	// longer exists, the lease has expired, or claim_owner no longer matches ownerID.
	RenewAgentRedriveLease(ctx context.Context, agentID, ownerID string, ttl time.Duration) (bool, error)

	// ReleaseAgentRedriveLease clears claim_owner and claim_until when owned by
	// ownerID and deletes the agent_delivery_holds marker in the same
	// transaction if zero awaiting_session rows remain.
	ReleaseAgentRedriveLease(ctx context.Context, agentID, ownerID string) error

	// ReholdClaimedMessage returns a claimed dispatched row back to
	// awaiting_session under its original hold_until when re-validation hits
	// a transient store or authz error or the re-drive pass times out before
	// dispatch (R3), syncing the hold marker in the same transaction.
	//
	// Caller invariant: ReholdClaimedMessage does not require a not_reached
	// proof stamp because it may ONLY be called on rows claimed in the current
	// re-drive pass that were NEVER handed to the runtime broker. Never call
	// ReholdClaimedMessage on a row after broker dispatch has been attempted,
	// as a live broker flush could race with the re-held state.
	ReholdClaimedMessage(ctx context.Context, agentID, messageID string, maxHeld int) (bool, error)

	// HasAgentDeliveryHold reports whether agentID currently has an
	// agent_delivery_holds marker row.
	HasAgentDeliveryHold(ctx context.Context, agentID string) (bool, error)

	// ListAgentDeliveryHoldAgentIDs returns the agent IDs that currently have
	// an agent_delivery_holds marker row, ordered by marker creation time.
	ListAgentDeliveryHoldAgentIDs(ctx context.Context) ([]string, error)

	// RecordNotReady upserts agentID's readiness streak in one transaction
	// (design §4.4, ptone/scion#11422):
	//  - no row, or row.RunID != runID → consecutive=1, first=now, last=now
	//  - now.Sub(row.LastFailureAt) < 10s → update reason/detail only, no increment
	//  - otherwise → consecutive++, last=now, update reason/detail
	// Returns the post-write row.
	RecordNotReady(ctx context.Context, agentID, runID, reason, detail string, now time.Time) (ReadinessStreak, error)

	// ResetReadinessStreak removes agentID's readiness streak row (DELETE WHERE
	// agent_id). Succeeds with nil error when no row exists.
	ResetReadinessStreak(ctx context.Context, agentID string) error

	// GetReadinessStreak returns agentID's current readiness streak, or
	// (nil, nil) when no row exists.
	GetReadinessStreak(ctx context.Context, agentID string) (*ReadinessStreak, error)

	// ListReadinessStreaks returns up to limit readiness streak rows with
	// consecutive >= minConsecutive, ordered by last_failure_at DESC, agent_id ASC.
	// Returns an empty slice when limit <= 0.
	ListReadinessStreaks(ctx context.Context, minConsecutive, limit int) ([]ReadinessStreak, error)

	// ExpireHeldMessagesForAgent atomically fails awaiting_session rows
	// for agentID with reason, syncs or removes the agent's hold marker in
	// the same transaction, and returns the rows that transitioned so callers
	// can send sender failure notices. When holdKinds is non-empty, only rows
	// whose hold_kind matches one of holdKinds ("" matches SQL NULL / session
	// holds) are expired.
	ExpireHeldMessagesForAgent(ctx context.Context, agentID, reason string, holdKinds ...string) ([]Message, error)

	// ExpireHeldMessagesPastDeadline atomically fails up to limit
	// awaiting_session rows whose hold_until <= database now with reason,
	// syncs or removes affected agents' hold markers in the same transaction,
	// and returns the rows that transitioned.
	ExpireHeldMessagesPastDeadline(ctx context.Context, reason string, limit int) ([]Message, error)

	// ExpireHeldMessagesPastDeadlineForAgent atomically fails all
	// awaiting_session rows for agentID whose hold_until <= database now with
	// reason, syncs or removes agentID's hold marker in the same transaction,
	// and returns the rows that transitioned (RV3-R1).
	ExpireHeldMessagesPastDeadlineForAgent(ctx context.Context, agentID, reason string) ([]Message, error)

	// RebindHeldMessagesLaunch atomically updates hold_launch_id to toLaunchID
	// on awaiting_session messages for agentID (and syncs
	// agent_delivery_holds.launch_id) when a suspended agent resumes or a
	// starting agent mints a new run incarnation, preserving each row's
	// hold_until and FIFO order.
	//
	// By default: all hold_kind="suspended" rows and unbound hold_kind="ready"
	// rows (hold_launch_id IS NULL) are rebound, and session/ready rows are
	// rebound when hold_launch_id matches fromLaunchID.
	//
	// When WithRebindReadySince attaches a non-zero cutoff to ctx, rebinding is
	// scoped strictly to the current start's pre-beginRun window: only unbound
	// hold_kind="ready" rows and hold_kind="ready" rows matching fromLaunchID
	// with created_at >= since are rebound, leaving session holds and any
	// pre-existing old-run holds untouched.
	RebindHeldMessagesLaunch(ctx context.Context, agentID, fromLaunchID, toLaunchID string) (int, error)
}

type redriveLeaseOwnerKey struct{}
type rebindReadySinceKey struct{}

// WithRebindReadySince attaches a start-window cutoff timestamp to ctx so
// RebindHeldMessagesLaunch rebinds only unbound hold_kind="ready" rows and
// hold_kind="ready" rows matching fromLaunchID created at or after since.
func WithRebindReadySince(ctx context.Context, since time.Time) context.Context {
	if since.IsZero() {
		return ctx
	}
	return context.WithValue(ctx, rebindReadySinceKey{}, since.UTC())
}

// RebindReadySinceFromContext returns the cutoff timestamp attached by
// WithRebindReadySince, or the zero time if none is set.
func RebindReadySinceFromContext(ctx context.Context) time.Time {
	if ctx == nil {
		return time.Time{}
	}
	if t, ok := ctx.Value(rebindReadySinceKey{}).(time.Time); ok {
		return t
	}
	return time.Time{}
}

// WithRedriveLeaseOwner attaches the active re-drive pass's lease owner token
// to ctx so ClaimHeldMessages fences row claims against cross-replica lease
// ownership inside the same database transaction.
func WithRedriveLeaseOwner(ctx context.Context, ownerID string) context.Context {
	if ownerID == "" {
		return ctx
	}
	return context.WithValue(ctx, redriveLeaseOwnerKey{}, ownerID)
}

// RedriveLeaseOwnerFromContext returns the re-drive lease owner token attached
// by WithRedriveLeaseOwner, or "" if none is set.
func RedriveLeaseOwnerFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(redriveLeaseOwnerKey{}).(string)
	return v
}

// TemplateStore defines template persistence operations.
type TemplateStore interface {
	// CreateTemplate creates a new template record.
	CreateTemplate(ctx context.Context, template *Template) error

	// GetTemplate retrieves a template by ID.
	// Returns ErrNotFound if the template doesn't exist.
	GetTemplate(ctx context.Context, id string) (*Template, error)

	// GetTemplateBySlug retrieves a template by its slug and scope.
	// Returns ErrNotFound if the template doesn't exist.
	GetTemplateBySlug(ctx context.Context, slug, scope, projectID string) (*Template, error)

	// UpdateTemplate updates an existing template's metadata.
	// Returns ErrNotFound if the template doesn't exist.
	//
	// It does not write the content columns: Files, ContentHash, the
	// fields derived from the files (Harness, DefaultHarnessConfig,
	// AgentConfig), the storage location of the files (Layout,
	// StoragePath, StorageBucket, StorageURI), and the commit's SourceURL
	// and Status. Those are written only by CreateTemplate and
	// UpdateTemplateContent, so a metadata edit can never revert a
	// concurrent commit or point a blob-layout row back at a legacy path
	// (ptone/scion#4221, ptone/scion#4967).
	UpdateTemplate(ctx context.Context, template *Template) error

	// UpdateTemplateContent writes the columns a commit owns (Files,
	// ContentHash, Harness, DefaultHarnessConfig, AgentConfig, Layout,
	// StoragePath, StorageBucket, StorageURI, Status, SourceURL, UpdatedBy)
	// only if the stored row still matches expected (compare-and-swap). It
	// never writes the metadata UpdateTemplate owns (Name, Slug,
	// DisplayName, Description, BaseTemplate, OwnerID, Scope, ScopeID,
	// ProjectID), so neither writer can revert the other
	// (ptone/scion#4221).
	// Returns ErrTemplateConflict when the row exists but no longer
	// matches, and ErrNotFound when it does not exist.
	UpdateTemplateContent(ctx context.Context, template *Template, expected TemplateContentPrecondition) error

	// SetTemplateAgentConfig writes only the AgentConfig snapshot of
	// template id, and only while the stored row has no snapshot and still
	// matches expected and the Updated time it read (one conditional
	// UPDATE). No other column changes, Updated included. It reports whether
	// a row was written: false with a nil error means the row already has a
	// snapshot, its content or layout changed, a concurrent write changed its
	// Updated time (ptone/scion#4674), or it no longer exists. A nil cfg
	// writes nothing. Used to
	// backfill rows committed before the snapshot existed (ptone/scion#4222).
	SetTemplateAgentConfig(ctx context.Context, id string, cfg *api.ScionConfig, expected TemplateContentPrecondition) (bool, error)

	// DeleteTemplate removes a template by ID.
	// Returns ErrNotFound if the template doesn't exist.
	DeleteTemplate(ctx context.Context, id string) error

	// DeleteTemplatesByScope removes all templates for a given scope.
	// Returns the number of deleted records. No error if zero rows affected.
	DeleteTemplatesByScope(ctx context.Context, scope, scopeID string) (int, error)

	// ListTemplates returns templates matching the filter criteria.
	ListTemplates(ctx context.Context, filter TemplateFilter, opts ListOptions) (*ListResult[Template], error)
}

// TemplateContentPrecondition is the state a template commit expects the
// stored row to be in (UpdateTemplateContent).
//
// ContentHash is the content hash the caller read before computing its new
// manifest. An empty ContentHash matches a row that has never been
// committed (no content hash yet).
//
// Layout is the storage layout the caller read (Template.Layout). It is
// part of the predicate because a row can move from the legacy layout to
// blobs without changing its content hash (ptone/scion#4221): a commit that
// read the legacy row must not overwrite the migrated one. An empty Layout
// matches a legacy row.
type TemplateContentPrecondition struct {
	ContentHash string
	Layout      string
}

// HarnessConfigContentPrecondition is the state a harness-config commit
// expects the stored row to be in (UpdateHarnessConfigContent).
//
// ContentHash is the content hash the caller read before computing its new
// manifest. An empty ContentHash matches a row that has never been
// committed (no content hash yet).
//
// Layout and StoragePath are the storage layout and storage path the caller
// read (ptone/scion#4219). A row can change either without changing its
// content hash: a commit migrates a legacy row to the blob layout and a new
// row-unique path, and the storage migration moves a legacy row to a
// hub-namespaced path (and may then delete the old tree). A commit that read
// the old location must not write it back, so both are part of the
// predicate. An empty Layout matches a legacy row, and an empty StoragePath
// matches a row without one.
type HarnessConfigContentPrecondition struct {
	ContentHash string
	Layout      string
	StoragePath string
}

// TemplateFilter defines criteria for filtering templates.
type TemplateFilter struct {
	Name      string // Exact match on template name
	Scope     string
	ScopeID   string
	ProjectID string // When set without Scope, returns global + project-scoped + user-scoped templates for this project
	UserID    string // When set with ProjectID (no Scope), also includes user-scoped templates for this user
	Harness   string
	OwnerID   string
	Status    string
	Search    string // Full-text search on name/description
	// StoragePath, when set, matches templates whose storage path is
	// exactly this value (used to find rows sharing a legacy path).
	StoragePath string
	// StoragePathPrefix, when set, matches templates whose storage path
	// starts with this value (used to find legacy rows nested under a
	// legacy path, such as pre-blob clones at <slug path>/<clone id>).
	StoragePathPrefix string
	// ProjectIDs, when non-nil, narrows the list to project-scoped
	// templates whose scope ID or (deprecated) project ID is in the set,
	// applied before COUNT and LIMIT. A non-nil empty set matches nothing;
	// nil applies no restriction. Only the agent delegated credential's
	// list sets it (.design/agent-delegation.md §11.8).
	ProjectIDs []string
	// AccessScope, when non-nil, pushes the caller's read boundary into the
	// store query before COUNT and LIMIT (ptone/scion#1965). Excluded from
	// JSON serialization so cursor bindings depend only on query parameters
	// and caller identity.
	AccessScope *CatalogAccessScope `json:"-"`
}

// HarnessConfigStore defines harness config persistence operations.
type HarnessConfigStore interface {
	// CreateHarnessConfig creates a new harness config record.
	CreateHarnessConfig(ctx context.Context, hc *HarnessConfig) error

	// GetHarnessConfig retrieves a harness config by ID.
	// Returns ErrNotFound if the harness config doesn't exist.
	GetHarnessConfig(ctx context.Context, id string) (*HarnessConfig, error)

	// GetHarnessConfigBySlug retrieves a harness config by its slug and scope.
	// Returns ErrNotFound if the harness config doesn't exist.
	GetHarnessConfigBySlug(ctx context.Context, slug, scope, scopeID string) (*HarnessConfig, error)

	// UpdateHarnessConfig updates an existing harness config's metadata
	// (name, slug, display name, description, scope, owner and the audit
	// fields). It does not write the content columns (Files, ContentHash,
	// Harness, Config, Status, SourceURL, SourceCommit, Layout, StorageURI,
	// StorageBucket, StoragePath) nor BuiltImage (ptone/scion#4219), ImageStatus or
	// ImageStatusCheckedAt (ptone/scion#4967): those change only through
	// UpdateHarnessConfigContent, UpdateHarnessConfigBuiltImage and
	// UpdateHarnessConfigImageStatus, so a metadata write from a stale read
	// cannot revert a commit or an image check.
	// Returns ErrNotFound if the harness config doesn't exist.
	UpdateHarnessConfig(ctx context.Context, hc *HarnessConfig) error

	// UpdateHarnessConfigContent writes the content columns of hc (Files,
	// ContentHash, Harness, Config, Status, Layout, StorageURI, StorageBucket,
	// StoragePath, SourceURL, SourceCommit, UpdatedBy) in one conditional update, only if
	// the stored row still matches expected. It never writes the metadata
	// columns or BuiltImage. Returns ErrHarnessConfigConflict when the row
	// exists but no longer matches, and ErrNotFound when it does not exist.
	UpdateHarnessConfigContent(ctx context.Context, hc *HarnessConfig, expected HarnessConfigContentPrecondition) error

	// UpdateHarnessConfigBuiltImage writes only the built_image column of
	// harness-config id (the image-build executor's narrow writer). It
	// keeps Updated at its stored value.
	// Returns ErrNotFound if the harness config doesn't exist.
	UpdateHarnessConfigBuiltImage(ctx context.Context, id, image string) error

	// DeleteHarnessConfig removes a harness config by ID.
	// Returns ErrNotFound if the harness config doesn't exist.
	DeleteHarnessConfig(ctx context.Context, id string) error

	// DeleteHarnessConfigsByScope removes all harness configs for a given scope.
	// Returns the number of deleted records. No error if zero rows affected.
	DeleteHarnessConfigsByScope(ctx context.Context, scope, scopeID string) (int, error)

	// ListHarnessConfigs returns harness configs matching the filter criteria.
	ListHarnessConfigs(ctx context.Context, filter HarnessConfigFilter, opts ListOptions) (*ListResult[HarnessConfig], error)

	// UpdateHarnessConfigImageStatus updates only the image_status and
	// image_status_checked_at columns for a harness config.
	UpdateHarnessConfigImageStatus(ctx context.Context, id, status string, checkedAt time.Time) error
}

// HarnessConfigFilter defines criteria for filtering harness configs.
type HarnessConfigFilter struct {
	Name        string // Exact match on name
	Scope       string
	ScopeID     string
	ProjectID   string // When set without Scope, returns global + project-scoped configs for this project
	Harness     string
	OwnerID     string
	Status      string
	ImageStatus string
	Search      string // Full-text search on name/description
	// StoragePath, when set, matches harness-configs whose storage path is
	// exactly this value (used to find rows sharing a legacy path).
	StoragePath string
	// StoragePathPrefix, when set, matches harness-configs whose storage
	// path starts with this value (used to find legacy rows nested under a
	// legacy path, such as pre-blob clones at <slug path>/<clone id>).
	StoragePathPrefix string
	// AccessScope, when non-nil, pushes the caller's read boundary into the
	// store query before COUNT and LIMIT (ptone/scion#1965). Excluded from
	// JSON serialization so cursor bindings depend only on query parameters
	// and caller identity.
	AccessScope *CatalogAccessScope `json:"-"`
}

// CatalogAccessScope narrows a template or harness-config list query to the
// rows a specific caller may read, applied in the store query before COUNT
// and LIMIT/cursor pagination (ptone/scion#1965). A nil AccessScope applies
// no restriction (unfiltered/admin view); a non-nil zero-value scope matches
// no rows (fail-closed).
type CatalogAccessScope struct {
	// IncludeHubScope matches hub-scoped ("global") catalog items.
	IncludeHubScope bool
	// CallerID, when non-empty, matches user-scoped items owned by CallerID
	// (scope = "user" AND owner_id = CallerID), preserving exact parity with
	// RelationshipRuleOwner.
	CallerID string
	// ProjectIDs matches project-scoped items whose scope_id is in the set
	// (scope = "project" AND scope_id IN (ProjectIDs...)).
	ProjectIDs []string
	// AllExceptProjects, when true, grants unrestricted access across all
	// scopes except project-scoped rows whose scope_id is in ExcludedProjectIDs.
	// Used when an admin principal has project-scoped AccessConstraints.
	AllExceptProjects  bool
	ExcludedProjectIDs []string
}

// UserStore defines user persistence operations.
type UserStore interface {
	// CreateUser creates a new user record.
	CreateUser(ctx context.Context, user *User) error

	// GetUser retrieves a user by ID.
	// Returns ErrNotFound if the user doesn't exist.
	GetUser(ctx context.Context, id string) (*User, error)

	// GetUsersByIDs retrieves users by a list of IDs in one lookup.
	// Returns only users that exist; missing or malformed IDs are silently
	// skipped. The returned map is keyed by user ID.
	GetUsersByIDs(ctx context.Context, ids []string) (map[string]*User, error)

	// GetUserByEmail retrieves a user by email. It never returns a
	// federated account (UserKindFederated), even for its synthetic
	// address: those are found only by GetFederatedUserByEmail and
	// GetFederatedUserBySubject.
	// Returns ErrNotFound if the user doesn't exist.
	GetUserByEmail(ctx context.Context, email string) (*User, error)

	// GetUserBySCIMExternalID retrieves a human user by their SCIM externalId.
	// Federated accounts and hub-issued test identities are excluded.
	// Returns ErrNotFound if no matching human user exists or externalID is empty.
	GetUserBySCIMExternalID(ctx context.Context, externalID string) (*User, error)

	// UpdateUser updates an existing user.
	// Returns ErrNotFound if the user doesn't exist, and ErrUserDeleting if
	// the user's status is UserStatusDeleting or the update would set it
	// (only MarkUserDeleting writes that status, and only the deletion's
	// completion ends it).
	UpdateUser(ctx context.Context, user *User) error

	// UpdateUserLastLogin sets only the last_login timestamp for a user.
	UpdateUserLastLogin(ctx context.Context, id string, t time.Time) error

	// UpdateUserLastSeen sets only the last_seen timestamp for a user.
	UpdateUserLastSeen(ctx context.Context, id string, t time.Time) error

	// DeleteUser removes a user by ID.
	// Returns ErrNotFound if the user doesn't exist.
	DeleteUser(ctx context.Context, id string) error

	// MarkUserDeleting sets the status of user id to UserStatusDeleting
	// (ptone/scion#2143). It is the only write of that status. Returns
	// ErrNotFound if the user does not exist.
	MarkUserDeleting(ctx context.Context, id string) error

	// MarkUserMerged sets the status of user id to UserStatusMerged
	// (ptone/scion#12661). It is the only write of that status. Returns
	// ErrNotFound if the user does not exist.
	MarkUserMerged(ctx context.Context, id string) error

	// LockUserRow locks the user row until the surrounding transaction ends
	// (ptone/scion#2769). On PostgreSQL exclusive=true runs
	// SELECT ... FOR UPDATE and exclusive=false runs SELECT ... FOR KEY SHARE,
	// so a user delete (exclusive) and an agent create or restore for that
	// user (shared) serialize under READ COMMITTED. FOR KEY SHARE conflicts
	// only with FOR UPDATE (and DELETE), so ordinary updates of the user row
	// (last seen, profile edits) do not wait on a create or restore. On
	// SQLite this is a plain read (SQLite already serializes writes at the
	// database level).
	//
	// Must be called inside a transaction (WithTx). Returns ErrNotFound if
	// the user does not exist.
	LockUserRow(ctx context.Context, id string, exclusive bool) error

	// ListUsers returns users matching the filter criteria. Federated
	// accounts (UserKindFederated) are never listed.
	ListUsers(ctx context.Context, filter UserFilter, opts ListOptions) (*ListResult[User], error)

	// IsUserInvitedOrActive returns true if a User record exists with the
	// given email and status in ("invited", "active"). Used by the
	// invite_only authorization gate as a replacement for IsEmailAllowListed.
	// A federated account never matches.
	IsUserInvitedOrActive(ctx context.Context, email string) (bool, error)

	// IncrementSessionGeneration atomically increments the user's
	// session_generation counter, invalidating all existing sessions.
	IncrementSessionGeneration(ctx context.Context, userID string) error

	// CreateTestFixtureUser creates a hub-issued test fixture user. It is
	// the only store path that writes Kind=UserKindTestFixture. It requires
	// Kind=UserKindTestFixture, a non-nil ExpiresAt, a non-empty IssuedBy,
	// an email in TestFixtureEmailDomain and the member or viewer role, and
	// returns ErrInvalidInput otherwise. A non-nil IssuerDelegationID must
	// be non-empty and is written once. CreateUser refuses all of these
	// rows, every admin kind and every email in a test identity domain
	// (IsReservedTestIdentityEmail) with ErrTestFixtureKindRefused.
	CreateTestFixtureUser(ctx context.Context, user *User) error

	// CountLiveTestFixtureUsers counts test fixture users whose expiry is
	// after now. A non-empty issuedBy restricts the count to that issuer.
	CountLiveTestFixtureUsers(ctx context.Context, issuedBy string, now time.Time) (int, error)

	// ListTestFixtureUsers returns test fixture users, newest first. A
	// non-empty issuedBy restricts the list to that issuer. A non-zero
	// liveAt keeps only users whose expiry is after liveAt. A positive
	// limit caps the number returned.
	ListTestFixtureUsers(ctx context.Context, issuedBy string, liveAt time.Time, limit int) ([]User, error)

	// ListExpiredTestFixtureUsers returns the test fixture users q selects,
	// ordered by (expires_at, id) ascending. The test identity expiry
	// reaper reads it: one query for the identities to hold (expired
	// within the grace period) and a keyset-paged one for the identities
	// to purge, so identities whose purge cannot complete never hide later
	// ones.
	ListExpiredTestFixtureUsers(ctx context.Context, q ExpiredTestFixtureQuery) ([]User, error)

	// LockTestFixtureIssuance serializes test fixture issuance until the
	// surrounding transaction ends, so that a live-count check and the
	// following insert are atomic across concurrent requests and hub
	// replicas. On PostgreSQL it takes the transaction-scoped advisory
	// lock LockTestIdentityIssuance; on SQLite, which serializes writers,
	// it is a no-op. Must be called inside WithTx.
	LockTestFixtureIssuance(ctx context.Context) error

	// ReplaceTestIdentityLoginCode stores code as the user's only
	// web-login code: it deletes any code row the user already has
	// (redeemed or not), then inserts code. It requires a non-empty
	// UserID, CodeHash and IssuedBy and a non-zero ExpiresAt, and returns
	// ErrInvalidInput otherwise. A concurrent replace for the same user
	// can fail with ErrAlreadyExists. Call it inside WithTx together with
	// the mint audit. It sets code.ID and code.Created when empty.
	ReplaceTestIdentityLoginCode(ctx context.Context, code *TestIdentityLoginCode) error

	// ConsumeTestIdentityLoginCode redeems the code with the given hash:
	// in one conditional update it sets consumed_at = now where the hash
	// matches, consumed_at is unset and expires_at is after now. It
	// returns the redeemed row when exactly one row changed. Otherwise it
	// returns ErrNotFound for an unknown hash,
	// ErrTestIdentityLoginCodeConsumed for a code already redeemed and
	// ErrTestIdentityLoginCodeExpired for an expired one. Of any number of
	// concurrent calls for one code, at most one succeeds.
	ConsumeTestIdentityLoginCode(ctx context.Context, codeHash string, now time.Time) (*TestIdentityLoginCode, error)

	// CountLiveTestAdminUsers counts admin-kind test identities (the
	// kinds UserKindTestHubAdmin and UserKindTestSuperAdmin) whose expiry
	// is after now. A non-empty kind restricts the count to that admin
	// kind; a non-empty issuedBy to that issuer. A kind that is not an
	// admin kind returns ErrInvalidInput.
	CountLiveTestAdminUsers(ctx context.Context, kind, issuedBy string, now time.Time) (int, error)

	// ListTestAdminUsers returns every admin-kind test identity, live or
	// not, oldest first.
	ListTestAdminUsers(ctx context.Context) ([]User, error)
}

// TestIdentityDelegationStore persists workload-bound issuer delegations
// (TestIdentityDelegation) and answers the per-delegation questions the
// issuance caps and management scope need. These are the only methods that
// write the delegation table.
type TestIdentityDelegationStore interface {
	// CreateTestIdentityDelegation creates a delegation. It requires a
	// grantor, a workload subject, exactly one scope, a positive member cap
	// and an expiry after the creation time, and returns ErrInvalidInput
	// otherwise. RevokedAt and RevokedBy must be unset. An empty ID is
	// generated; Created defaults to now. It creates human-grantor
	// delegations only: any GrantorKind other than empty or
	// DelegationGrantorHuman, or a set HubID or MarkerCreatedAt, returns
	// ErrInvalidInput (an offline delegation is written only by the offline
	// host command `scion server test-infra delegate`).
	CreateTestIdentityDelegation(ctx context.Context, d *TestIdentityDelegation) error

	// GetTestIdentityDelegation returns a delegation by ID, or ErrNotFound
	// (also for an ID that is not a UUID).
	GetTestIdentityDelegation(ctx context.Context, id string) (*TestIdentityDelegation, error)

	// ListTestIdentityDelegations returns delegations, newest first. A
	// non-empty grantorID restricts the list to that grantor. A positive
	// limit caps the number returned.
	ListTestIdentityDelegations(ctx context.Context, grantorID string, limit int) ([]TestIdentityDelegation, error)

	// RevokeTestIdentityDelegation sets RevokedAt and RevokedBy on a
	// delegation that is not yet revoked and reports changed=true. Revoking
	// a revoked delegation changes nothing and reports changed=false with a
	// nil error, so of two concurrent revocations exactly one reports a
	// change. Returns ErrNotFound for an unknown ID.
	RevokeTestIdentityDelegation(ctx context.Context, id, revokedBy string, at time.Time) (changed bool, err error)

	// CountLiveTestFixtureUsersByDelegation counts test fixture users
	// issued through delegationID whose expiry is after now.
	CountLiveTestFixtureUsersByDelegation(ctx context.Context, delegationID string, now time.Time) (int, error)

	// CountLiveTestAdminUsersByDelegation counts admin-kind test
	// identities (either kind) issued through delegationID whose expiry is
	// after now. An empty delegationID returns ErrInvalidInput.
	CountLiveTestAdminUsersByDelegation(ctx context.Context, delegationID string, now time.Time) (int, error)

	// ListTestFixtureUsersByDelegation returns test fixture users issued
	// through delegationID, newest first, with ListTestFixtureUsers'
	// liveAt and limit semantics.
	ListTestFixtureUsersByDelegation(ctx context.Context, delegationID string, liveAt time.Time, limit int) ([]User, error)

	// GetTestInfraBinding reads the test infrastructure marker's hub
	// id, class and creation time, live, for the offline delegation redeem
	// gate (ptone/scion#4240, phase DL). It returns ErrNotFound when there
	// is no marker. It is read-only and never loads the marker's web
	// session key or attested facts; only the offline host commands write
	// the marker.
	GetTestInfraBinding(ctx context.Context) (*TestInfraBinding, error)
}

// UserFilter defines criteria for filtering users.
type UserFilter struct {
	Role          string
	Status        string
	ExcludeStatus string // exclude users with this status (e.g., "invited")
	Search        string // fuzzy match on email and display_name
}

// AllowListStore defines operations for the email allow list used in invite_only mode.
type AllowListStore interface {
	AddAllowListEntry(ctx context.Context, entry *AllowListEntry) error
	RemoveAllowListEntry(ctx context.Context, email string) error
	GetAllowListEntry(ctx context.Context, email string) (*AllowListEntry, error)
	ListAllowListEntries(ctx context.Context, opts ListOptions) (*ListResult[AllowListEntry], error)
	IsEmailAllowListed(ctx context.Context, email string) (bool, error)
	BulkAddAllowListEntries(ctx context.Context, entries []*AllowListEntry) (added int, skipped int, err error)
	ListEmailDomains(ctx context.Context) ([]string, error)
	UpdateAllowListEntryInviteID(ctx context.Context, email string, inviteID string) error
	ListAllowListEntriesWithInvites(ctx context.Context, opts ListOptions) (*ListResult[AllowListEntryWithInvite], error)
}

// InviteCodeStore defines operations for invite code management.
type InviteCodeStore interface {
	CreateInviteCode(ctx context.Context, invite *InviteCode) error
	GetInviteCodeByHash(ctx context.Context, codeHash string) (*InviteCode, error)
	GetInviteCode(ctx context.Context, id string) (*InviteCode, error)
	ListInviteCodes(ctx context.Context, opts ListOptions) (*ListResult[InviteCode], error)
	IncrementInviteUseCount(ctx context.Context, id string) error
	RevokeInviteCode(ctx context.Context, id string) error
	DeleteInviteCode(ctx context.Context, id string) error
	GetInviteStats(ctx context.Context) (*InviteStats, error)
}

// ProjectProviderStore defines project-broker relationship operations.
type ProjectProviderStore interface {
	// AddProjectProvider adds a broker as a provider to a project.
	AddProjectProvider(ctx context.Context, provider *ProjectProvider) error

	// RemoveProjectProvider removes a broker from a project's providers.
	RemoveProjectProvider(ctx context.Context, projectID, brokerID string) error

	// GetProjectProvider returns a specific provider by project and broker ID.
	// Returns ErrNotFound if the provider relationship doesn't exist.
	GetProjectProvider(ctx context.Context, projectID, brokerID string) (*ProjectProvider, error)

	// GetProjectProviders returns all providers to a project.
	GetProjectProviders(ctx context.Context, projectID string) ([]ProjectProvider, error)

	// GetBrokerProjects returns all projects a broker provides for.
	GetBrokerProjects(ctx context.Context, brokerID string) ([]ProjectProvider, error)

	// UpdateProviderStatus updates a provider's status and last seen time.
	UpdateProviderStatus(ctx context.Context, projectID, brokerID, status string) error

	// DeleteProjectProvidersByProject removes all provider relationships for a project.
	// Returns the number of providers deleted.
	DeleteProjectProvidersByProject(ctx context.Context, projectID string) (int, error)
}

// EnvVarStore defines environment variable persistence operations.
type EnvVarStore interface {
	// CreateEnvVar creates a new environment variable.
	// Returns ErrAlreadyExists if an env var with the same key+scope+scopeId exists.
	CreateEnvVar(ctx context.Context, envVar *EnvVar) error

	// GetEnvVar retrieves an environment variable by key, scope, and scopeId.
	// Returns ErrNotFound if the env var doesn't exist.
	GetEnvVar(ctx context.Context, key, scope, scopeID string) (*EnvVar, error)

	// UpdateEnvVar updates an existing environment variable.
	// Returns ErrNotFound if the env var doesn't exist.
	UpdateEnvVar(ctx context.Context, envVar *EnvVar) error

	// UpsertEnvVar creates or updates an environment variable.
	// Uses key+scope+scopeId as the unique identifier.
	UpsertEnvVar(ctx context.Context, envVar *EnvVar) (created bool, err error)

	// DeleteEnvVar removes an environment variable.
	// Returns ErrNotFound if the env var doesn't exist.
	DeleteEnvVar(ctx context.Context, key, scope, scopeID string) error

	// DeleteEnvVarsByScope removes all environment variables for a given scope.
	// Returns the number of deleted records. No error if zero rows affected.
	DeleteEnvVarsByScope(ctx context.Context, scope, scopeID string) (int, error)

	// ListEnvVars returns environment variables matching the filter criteria.
	ListEnvVars(ctx context.Context, filter EnvVarFilter) ([]EnvVar, error)

	// ListProgenyEnvVars returns user-scoped env vars with allowProgeny=true and
	// injectionMode="always" whose createdBy is in the given ancestorIDs chain.
	// ancestorIDs is expected in Agent.Ancestry order (root-first: [root, ..., parent]).
	// Returned env vars are ordered by Key ascending and, for duplicate keys,
	// nearest ancestor first (highest index in ancestorIDs) so first-match
	// callers resolve the nearest ancestor deterministically.
	ListProgenyEnvVars(ctx context.Context, ancestorIDs []string) ([]EnvVar, error)
}

// EnvVarFilter defines criteria for filtering environment variables.
type EnvVarFilter struct {
	Scope   string // Required: user, project, runtime_broker
	ScopeID string // Required: ID of the scoped entity
	Key     string // Optional: filter by specific key
}

// SecretStore defines secret persistence operations.
type SecretStore interface {
	// CreateSecret creates a new secret.
	// Returns ErrAlreadyExists if a secret with the same key+scope+scopeId exists.
	CreateSecret(ctx context.Context, secret *Secret) error

	// GetSecret retrieves secret metadata by key, scope, and scopeId.
	// Returns ErrNotFound if the secret doesn't exist.
	// Note: The EncryptedValue is populated but should not be exposed via API.
	GetSecret(ctx context.Context, key, scope, scopeID string) (*Secret, error)

	// UpdateSecret updates an existing secret.
	// Increments the version automatically.
	// Returns ErrNotFound if the secret doesn't exist.
	UpdateSecret(ctx context.Context, secret *Secret) error

	// UpdateSecretRefIfMatches conditionally updates only the SecretRef column,
	// applying the change and incrementing Version only if the row's current
	// ID, SecretRef, Version, and SecretType all match expected. Returns
	// applied=false (no error) if the row doesn't exist or any field fails to
	// match — e.g. a concurrent Set() raced ahead and updated the value/ref,
	// an old binary rewrote the value through the same ref string (Version
	// bumped), or a delete-and-recreate replaced the row with a new ID at the
	// same (SecretRef, Version). Returns ErrInvalidInput if expected.ID is not
	// a valid UUID. Every other column is left untouched, so callers that only
	// need to repoint the ref never clobber a concurrent metadata edit the way
	// a GetSecret-then-UpdateSecret read-modify-write would (ptone/scion#2152
	// round-2 review finding 11). The write is fenced (see
	// SecretEncryptionStore): under a policy, clearing the ref of a row with
	// an empty value returns ErrEncryptionPolicyMismatch.
	UpdateSecretRefIfMatches(ctx context.Context, key, scope, scopeID string, expected SecretRefCondition, newRef string) (applied bool, err error)

	// UpdateSecretRefAndClearValueIfMatches is UpdateSecretRefIfMatches that
	// also clears EncryptedValue to "" in the same atomic compare-and-set
	// transaction. Used by secret-backend migration when switching a
	// non-internal secret from local storage to an external reference so that
	// the local copy is dropped only if the row still matches expected (ID,
	// SecretRef, Version, and SecretType), leaving all other columns untouched.
	// Internal secrets keep their local backup and use UpdateSecretRefIfMatches
	// instead. Fenced under SecretEncryptionStore: under a policy, an empty
	// newRef returns ErrEncryptionPolicyMismatch because the row would hold
	// neither a value nor a ref.
	UpdateSecretRefAndClearValueIfMatches(ctx context.Context, key, scope, scopeID string, expected SecretRefCondition, newRef string) (applied bool, err error)

	// UpdateSecretValueIfVersion conditionally replaces only the
	// EncryptedValue column, applying the change and incrementing Version
	// only if the row's current Version equals expectedVersion. Returns
	// applied=false (no error) if the row doesn't exist or its Version has
	// moved on, e.g. a concurrent writer updated it first. Callers use it
	// for compare-and-swap read-modify-write on a value they own: read the
	// row with GetSecret, compute the new value, then retry on applied=false.
	UpdateSecretValueIfVersion(ctx context.Context, key, scope, scopeID string, expectedVersion int, newEncryptedValue string) (applied bool, err error)

	// UpsertSecret creates or updates a secret.
	// Uses key+scope+scopeId as the unique identifier.
	UpsertSecret(ctx context.Context, secret *Secret) (created bool, err error)

	// DeleteSecret removes a secret.
	// Returns ErrNotFound if the secret doesn't exist.
	DeleteSecret(ctx context.Context, key, scope, scopeID string) error

	// DeleteSecretsByScope removes all secrets for a given scope.
	// Returns the number of deleted records. No error if zero rows affected.
	DeleteSecretsByScope(ctx context.Context, scope, scopeID string) (int, error)

	// ListSecrets returns secret metadata matching the filter criteria.
	// Note: EncryptedValue is NOT populated in the returned secrets.
	ListSecrets(ctx context.Context, filter SecretFilter) ([]Secret, error)

	// GetSecretValue retrieves the encrypted value of a secret.
	// This is used internally for environment resolution.
	// Returns ErrNotFound if the secret doesn't exist.
	GetSecretValue(ctx context.Context, key, scope, scopeID string) (encryptedValue string, err error)

	// UpdateSecretMeta updates metadata fields of an existing secret without
	// modifying the encrypted value. Version is intentionally left unchanged
	// so metadata-only PATCHes (e.g. toggling description or allowAuthRefresh)
	// do not spuriously break compare-and-swap value updates.
	// Returns the updated secret. Returns ErrNotFound if the secret doesn't exist.
	UpdateSecretMeta(ctx context.Context, key, scope, scopeID string, meta *SecretMetaUpdate) (*Secret, error)

	// ListProgenySecrets returns user-scoped secrets with allowProgeny=true
	// whose createdBy is in the given set of ancestor IDs.
	// Note: EncryptedValue is NOT populated in the returned secrets.
	ListProgenySecrets(ctx context.Context, ancestorIDs []string) ([]Secret, error)

	// ScanSecretPayloads is the privileged, paginated payload scan of the
	// encryption migration and the startup audit (ptone/scion#1530 §6).
	// It returns up to limit rows (1..MaxSecretPayloadScan, otherwise
	// ErrInvalidInput) of every scope and scope ID with ID > afterID, in
	// ascending ID order; afterID "" starts at the beginning. Rows carry
	// EncryptedValue: callers must never log or return it.
	ScanSecretPayloads(ctx context.Context, afterID string, limit int) ([]SecretPayload, error)

	// ReplaceSecretCiphertext replaces only the EncryptedValue of the row
	// with this ID, and only while its Version equals expectedVersion and
	// its EncryptedValue equals expectedCiphertext byte for byte. Version,
	// timestamps, ID, SecretRef and all other metadata are preserved, so a
	// re-encryption is never seen as a credential change. It returns
	// applied=false (no error) when the row is gone or either check fails.
	// The replacement passes the encryption policy fence like every other
	// payload write.
	ReplaceSecretCiphertext(ctx context.Context, id string, expectedVersion int, expectedCiphertext, replacement string) (applied bool, err error)

	// AttributeUserSecretToOwner sets created_by to scope_id on the
	// user-scope secret row with this ID, and only while its created_by
	// equals expectedCreatedBy. It is the repair write of the legacy user
	// secret attribution migration, which moves rows captured by an agent
	// before ptone/scion#1557 from "agent:<uuid>" to their owner. The
	// decision depends only on the row's identity, scope, owner and
	// created_by, never on its payload, so a concurrent value write (for
	// example a credential refresh) does not defeat it. Version,
	// timestamps, the payload and every other column are preserved, so the
	// repair is never seen as a credential change. It returns applied=false
	// (no error) when the row is gone, is not user-scoped, has an empty
	// scope_id, or its created_by differs.
	AttributeUserSecretToOwner(ctx context.Context, id string, expectedCreatedBy string) (applied bool, err error)
}

// MaxSecretPayloadScan is the largest ScanSecretPayloads page.
const MaxSecretPayloadScan = 500

// SecretEncryptionStore holds the database encryption policy and the
// encryption migration records (ptone/scion#1530 §6). Neither table holds
// key material.
//
// Policy fence: once the policy row exists (in any state), every
// payload-changing secret write (CreateSecret, UpdateSecret, UpsertSecret,
// UpdateSecretValueIfVersion, ReplaceSecretCiphertext) accepts only an
// enc:v2: value under one of AllowedWriteKIDs, or an empty value with a
// non-empty SecretRef, and otherwise returns ErrEncryptionPolicyMismatch
// without writing. Under a policy no write (UpdateSecretRefIfMatches,
// UpdateSecretRefAndClearValueIfMatches, and unchanged-value writes included)
// may leave a row with neither a value nor a SecretRef. Metadata-only writes
// and deletes are not fenced.
//
// Transitions (UpdateEncryptionPolicy, CreateEncryptionMigration,
// UpdateEncryptionMigration) inside a WithTx transaction that has already
// run a fenced write return ErrPolicyTransitionAfterFencedWrite: run them
// in their own short transaction, or before any fenced write.
type SecretEncryptionStore interface {
	// GetEncryptionPolicy returns the policy, or ErrNotFound when no
	// policy exists (the fence is off).
	GetEncryptionPolicy(ctx context.Context) (*EncryptionPolicy, error)

	// UpdateEncryptionPolicy stores next only while the current
	// generation equals expectedGeneration (0: no policy yet, which
	// creates it). next.Generation must be expectedGeneration+1 and next
	// must be valid, otherwise ErrInvalidInput. It returns applied=false
	// (no error) when the generation has moved on. The transition holds
	// an exclusive lock on the policy row where the database supports it.
	UpdateEncryptionPolicy(ctx context.Context, expectedGeneration int64, next EncryptionPolicy) (applied bool, err error)

	// CreateEncryptionMigration stores a new migration record; ErrAlreadyExists
	// if its ID is taken.
	CreateEncryptionMigration(ctx context.Context, m *EncryptionMigration) error

	// GetEncryptionMigration returns the migration record, or ErrNotFound.
	GetEncryptionMigration(ctx context.Context, id string) (*EncryptionMigration, error)

	// UpdateEncryptionMigration replaces the mutable fields of the record
	// (state, cursor, counts, plaintext admission) only while its state is
	// expectedState; applied=false otherwise. A verified record never
	// keeps plaintext admission.
	UpdateEncryptionMigration(ctx context.Context, m *EncryptionMigration, expectedState EncryptionMigrationState) (applied bool, err error)
}

// SecretRefCondition specifies the expected row identity and state for a
// conditional SecretRef compare-and-set. All four fields must match the
// current row: ID (a valid UUID, closing delete-and-recreate ABA where a new
// row happens to reuse the same SecretRef and Version), Ref, Version, and
// SecretType.
type SecretRefCondition struct {
	ID         string
	Ref        string
	Version    int
	SecretType string
}

// SecretFilter defines criteria for filtering secrets.
type SecretFilter struct {
	Scope   string // Required: user, project, runtime_broker
	ScopeID string // Required: ID of the scoped entity
	Key     string // Optional: filter by specific key
	Type    string // Optional: filter by secret type (environment, variable, file)
}

// =============================================================================
// Groups and Policies (Hub Permissions System)
// =============================================================================

// GroupStore defines group-related persistence operations.
type GroupStore interface {
	// CreateGroup creates a new group record.
	// Returns ErrAlreadyExists if a group with the same slug exists.
	CreateGroup(ctx context.Context, group *Group) error

	// GetGroup retrieves a group by ID.
	// Returns ErrNotFound if the group doesn't exist.
	GetGroup(ctx context.Context, id string) (*Group, error)

	// GetGroupBySlug retrieves a group by its slug.
	// Returns ErrNotFound if the group doesn't exist.
	GetGroupBySlug(ctx context.Context, slug string) (*Group, error)

	// GetGroupBySCIMExternalID retrieves a group by its SCIM externalId.
	// Returns ErrNotFound if no matching group exists or externalID is empty.
	GetGroupBySCIMExternalID(ctx context.Context, externalID string) (*Group, error)

	// UpdateGroup updates an existing group.
	// Returns ErrNotFound if the group doesn't exist.
	UpdateGroup(ctx context.Context, group *Group) error

	// LockGroupRow acquires an exclusive row lock (SELECT ... FOR UPDATE on
	// Postgres) on the group row until the surrounding transaction ends. On
	// SQLite all writes are database-serialized, so it performs an existence
	// check. Returns ErrNotFound if no group with id exists.
	LockGroupRow(ctx context.Context, id string) error

	// DeleteGroup removes a group by ID.
	// Also removes all group memberships (both as parent and as member).
	// Returns ErrNotFound if the group doesn't exist.
	DeleteGroup(ctx context.Context, id string) error

	// ListGroups returns groups matching the filter criteria.
	ListGroups(ctx context.Context, filter GroupFilter, opts ListOptions) (*ListResult[Group], error)

	// AddGroupMember adds a user or group as a member of a group.
	// Returns ErrAlreadyExists if the membership already exists.
	AddGroupMember(ctx context.Context, member *GroupMember) error

	// RemoveGroupMember removes a member from a group.
	// Returns ErrNotFound if the membership doesn't exist.
	RemoveGroupMember(ctx context.Context, groupID, memberType, memberID string) error

	// UpdateGroupMemberRole updates the role of an existing group member.
	// Returns ErrNotFound if the membership doesn't exist.
	UpdateGroupMemberRole(ctx context.Context, groupID, memberType, memberID, newRole string) error

	// GetGroupMembers returns all members of a group.
	GetGroupMembers(ctx context.Context, groupID string) ([]GroupMember, error)

	// GetUserGroups returns all groups a user is a direct member of.
	GetUserGroups(ctx context.Context, userID string) ([]GroupMember, error)

	// GetGroupMembership returns a specific membership record.
	// Returns ErrNotFound if the membership doesn't exist.
	GetGroupMembership(ctx context.Context, groupID, memberType, memberID string) (*GroupMember, error)

	// WouldCreateCycle checks if adding memberGroupID to groupID would create a cycle.
	// Returns true if a cycle would be created.
	WouldCreateCycle(ctx context.Context, groupID, memberGroupID string) (bool, error)

	// GetGroupByProjectID retrieves the project_agents group associated with a project.
	// Returns ErrNotFound if no project group exists for this project.
	GetGroupByProjectID(ctx context.Context, projectID string) (*Group, error)

	// GetEffectiveGroups returns all groups a user belongs to, including
	// transitive memberships through nested groups.
	GetEffectiveGroups(ctx context.Context, userID string) ([]string, error)

	// GetEffectiveGroupsForUsers returns, per user, all groups each user belongs
	// to, including transitive memberships through nested groups (same active
	// and expiry rules and transitive closure as GetEffectiveGroups).
	GetEffectiveGroupsForUsers(ctx context.Context, userIDs []string) (map[string][]string, error)

	// GetEffectiveGroupsForAgent returns all groups an agent belongs to,
	// including the implicit project_agents group and transitive parent groups.
	GetEffectiveGroupsForAgent(ctx context.Context, agentID string) ([]string, error)

	// GetEffectiveGroupMemberUserIDs returns all distinct active (non-expired)
	// user IDs who belong to groupID directly or transitively through nested
	// child groups, sorted ascending.
	GetEffectiveGroupMemberUserIDs(ctx context.Context, groupID string) ([]string, error)

	// GetParentGroups returns all ancestor groups of the given group —
	// i.e., groups that transitively contain this group as a child.
	// Used by delegation checks to compute the full authority inherited
	// through group membership.
	GetParentGroups(ctx context.Context, groupID string) ([]string, error)

	// RemoveChildGroupEdge removes the edge that makes childGroupID a direct
	// child group of parentGroupID. It returns ErrNotFound when no edge row
	// was deleted, including when another transaction removed it first.
	// It refuses project_agents parent groups with ErrInvalidInput, as
	// RemoveGroupMember does, but unlike RemoveGroupMember it does not bump
	// the parent group's updated timestamp.
	RemoveChildGroupEdge(ctx context.Context, parentGroupID, childGroupID string) error

	// GetDirectParentGroupIDs returns the IDs of the groups that contain the
	// given group as a direct child group (one level only, no ancestors). A
	// group with a self-edge is included in its own result. The result is
	// sorted and empty, not ErrNotFound, when there are none.
	GetDirectParentGroupIDs(ctx context.Context, groupID string) ([]string, error)

	// CountGroupMembersByRole counts how many members of a group have the given role.
	// Only memberships that still reference a user or an agent are counted;
	// orphaned rows (user and agent both cleared by ON DELETE SET NULL) are not.
	CountGroupMembersByRole(ctx context.Context, groupID, role string) (int, error)

	// DeleteGroupMembershipsForUser removes every group membership of the
	// given user and returns the number of rows removed. Call it before the
	// user row is deleted: the FK is ON DELETE SET NULL, so afterwards the
	// rows no longer carry the user ID (ptone/scion#2769). In the same
	// transaction it releases the active max_members_per_group reservation
	// each deleted membership held (expired memberships included).
	//
	// Must be called inside the same transaction as the user delete. On
	// PostgreSQL it first locks the groups the user owns (SELECT ... FOR NO
	// KEY UPDATE ordered by ID), so the transaction locks owned group rows
	// before membership rows, matching ProjectDeletionService's
	// group-row-then-memberships order and avoiding a deadlock with a
	// concurrent project delete. The strength is FOR NO KEY UPDATE, the lock
	// the user-row delete's owner_id SET NULL takes, not FOR UPDATE: it must
	// not conflict with the FK check's FOR KEY SHARE taken when a membership,
	// child-group edge or policy binding referencing the group is inserted.
	DeleteGroupMembershipsForUser(ctx context.Context, userID string) (int, error)

	// DeleteGroupMembershipsForAgents removes every group membership of the
	// given agents and returns the number of rows removed. Call it before the
	// agent rows are deleted, for the same reason as
	// DeleteGroupMembershipsForUser, and releases their max_members_per_group
	// reservations the same way. An empty ids slice is a no-op.
	DeleteGroupMembershipsForAgents(ctx context.Context, ids []string) (int, error)

	// DeleteOrphanedGroupMemberships removes group memberships whose user and
	// agent are both NULL and returns the number of rows removed. Such rows
	// are always orphans: group-in-group membership uses the child-group
	// edge, never a membership row. Idempotent.
	DeleteOrphanedGroupMemberships(ctx context.Context) (int, error)

	// GetGroupsByIDs retrieves groups by a list of IDs.
	// Returns only groups that exist; missing IDs are silently skipped.
	GetGroupsByIDs(ctx context.Context, ids []string) ([]Group, error)

	// LockInvitedHubRoleGuard serializes group-mediated invited-user
	// hub-role checks until the surrounding transaction ends, preventing
	// READ COMMITTED write skew between granting a built-in system hub role
	// to a group and adding an invited user or child group to a group
	// (ptone/scion#8081). Must be called inside WithTx before taking other
	// transaction locks (returns ErrInvalidInput outside WithTx). On
	// PostgreSQL it acquires transaction-scoped LockInvitedHubRoleGuard; on
	// SQLite, which serializes write transactions, it is a no-op once
	// inside WithTx.
	LockInvitedHubRoleGuard(ctx context.Context) error

	// ListUserGroupMembershipIntervals returns userID's direct (1-hop) stored
	// user group memberships along with each direct edge's [AddedAt, ExpiresAt)
	// window, including expired rows still present in the store so
	// interval-union continuity checks can distinguish overlapping handoffs
	// from gaps. Untimed group-in-group hops (group_child_groups) are
	// excluded.
	ListUserGroupMembershipIntervals(ctx context.Context, userID string) ([]EffectiveGroupInterval, error)

	// ListExpiredGroupMemberships returns user group memberships whose
	// ExpiresAt falls in (from, to] (i.e. from < ExpiresAt <= to).
	ListExpiredGroupMemberships(ctx context.Context, from, to time.Time) ([]*GroupMember, error)
}

// EffectiveGroupInterval represents one direct (1-hop) user group membership
// and its [AddedAt, ExpiresAt) interval. Untimed group-in-group hops
// (group_child_groups) are excluded.
type EffectiveGroupInterval struct {
	GroupID   string
	AddedAt   time.Time
	ExpiresAt *time.Time
}

// GroupFilter defines criteria for filtering groups.
type GroupFilter struct {
	OwnerID   string // Filter by owner
	ParentID  string // Filter by parent group
	GroupType string // Filter by group type ("explicit" or "project_agents")
	ProjectID string // Filter by project ID (for project_agents groups)
	Search    string // Case-insensitive match on name or slug
}

// PrincipalRef identifies a principal by type and ID.
// Used for bulk policy lookups across multiple principals.
type PrincipalRef struct {
	Type string // "user", "group", or "agent"
	ID   string // Principal UUID
}

// R-5: PolicyStore interface and PolicyFilter removed — CO1 cutover
// deleted the legacy evaluator and all production Policy reads/writes.
// Ent schema files (policy.go, policybinding.go) retained for now per
// brief constraint (schema migration out of scope).

// =============================================================================
// User Access Tokens (UATs)
// =============================================================================

// UserAccessTokenStore defines user access token persistence operations.
type UserAccessTokenStore interface {
	// CreateUserAccessToken creates a new user access token record.
	CreateUserAccessToken(ctx context.Context, token *UserAccessToken) error

	// GetUserAccessToken retrieves a user access token by ID.
	// Returns ErrNotFound if the token doesn't exist.
	GetUserAccessToken(ctx context.Context, id string) (*UserAccessToken, error)

	// GetUserAccessTokenByHash retrieves a user access token by its key hash.
	// Returns ErrNotFound if the token doesn't exist.
	GetUserAccessTokenByHash(ctx context.Context, hash string) (*UserAccessToken, error)

	// UpdateUserAccessTokenLastUsed updates the last used timestamp.
	UpdateUserAccessTokenLastUsed(ctx context.Context, id string) error

	// RevokeUserAccessToken marks a token as revoked.
	// Returns ErrNotFound if the token doesn't exist.
	RevokeUserAccessToken(ctx context.Context, id string) error

	// DeleteUserAccessToken permanently removes a token by ID.
	// Returns ErrNotFound if the token doesn't exist.
	DeleteUserAccessToken(ctx context.Context, id string) error

	// ListUserAccessTokens returns all non-deleted tokens for a user.
	ListUserAccessTokens(ctx context.Context, userID string) ([]UserAccessToken, error)

	// CountUserAccessTokens returns the number of active (non-revoked) tokens for a user.
	CountUserAccessTokens(ctx context.Context, userID string) (int, error)

	// RevokeUserAccessTokensForUser revokes every unrevoked token of userID
	// and returns how many it revoked (ptone/scion#2143).
	RevokeUserAccessTokensForUser(ctx context.Context, userID string) (int, error)

	// RevokeUserAccessTokensForUserProject revokes every unrevoked token of
	// userID whose boundary is the project projectID, and returns the IDs
	// it revoked. Hub-boundary tokens and tokens bounded to other projects
	// are not touched. Used by a project leave, in its transaction
	// (ptone/scion#7494).
	RevokeUserAccessTokensForUserProject(ctx context.Context, userID, projectID string) ([]string, error)

	// DeleteUserAccessTokensByProject permanently removes all "project"-boundary
	// tokens scoped to projectID. A hub-boundary token belonging to one of the
	// project's members is never removed by this call, even if that member
	// loses access to the project as a result of its deletion.
	// Returns the number of tokens deleted.
	DeleteUserAccessTokensByProject(ctx context.Context, projectID string) (int, error)

	// LockUserForTokens acquires a per-user serialization lock for token
	// mutations. On PostgreSQL this executes SELECT ... FOR UPDATE on the
	// user row, serializing concurrent token transactions for the same user.
	// On SQLite this is a plain read (SQLite already serializes writes at
	// the database level).
	//
	// Must be called inside a transaction (WithTx) before any token count
	// or mutation. Returns ErrNotFound if the user does not exist.
	LockUserForTokens(ctx context.Context, userID string) error
}

// =============================================================================
// SCIM 2.0 Bearer Tokens
// =============================================================================

// SCIMTokenStore defines persistence operations for SCIM 2.0 provisioning bearer tokens.
type SCIMTokenStore interface {
	// CreateSCIMToken persists a new SCIM bearer token record.
	// Returns ErrAlreadyExists on duplicate ID or key hash.
	CreateSCIMToken(ctx context.Context, tok *SCIMToken) error

	// GetSCIMToken retrieves a SCIM bearer token by ID.
	// Returns ErrNotFound if no token matches id.
	GetSCIMToken(ctx context.Context, id string) (*SCIMToken, error)

	// GetSCIMTokenByHash retrieves a SCIM bearer token by its SHA-256 hex digest.
	// Returns ErrNotFound if no token matches keyHash.
	GetSCIMTokenByHash(ctx context.Context, keyHash string) (*SCIMToken, error)

	// ListSCIMTokens lists SCIM bearer tokens ordered newest first
	// (created DESC, id DESC) using keyset cursor pagination bounded by
	// opts.Limit. When includeRevoked is false, revoked tokens are excluded.
	ListSCIMTokens(ctx context.Context, includeRevoked bool, opts ListOptions) (*ListResult[SCIMToken], error)

	// CountActiveSCIMTokens returns the number of currently active tokens
	// (not revoked and either non-expiring or expiring strictly after now).
	// If now is zero, the store falls back to its own clock; callers should
	// pass their canonical UTC timestamp so token creation, expiry checks, and
	// active-cap checks use a single clock source.
	// When invoked inside WithTx on PostgreSQL, it acquires LockSCIMTokenIssuance
	// so concurrent cap checks and creations serialize across replicas.
	CountActiveSCIMTokens(ctx context.Context, now time.Time) (int, error)

	// RevokeSCIMToken marks a token as revoked with actor and timestamp
	// metadata. The update is conditional on the token not being revoked: a
	// token that is already revoked is left unchanged and reports
	// revoked=false. Returns ErrNotFound if no token matches id.
	RevokeSCIMToken(ctx context.Context, id, revokedBy string, revokedAt time.Time) (revoked bool, err error)

	// DeleteSCIMToken permanently removes a SCIM bearer token by ID.
	// Returns ErrNotFound if no token matches id.
	DeleteSCIMToken(ctx context.Context, id string) error

	// TouchSCIMTokenLastUsed updates the last_used timestamp of a token.
	TouchSCIMTokenLastUsed(ctx context.Context, id string, usedAt time.Time) error
}

// =============================================================================
// Broker Secrets (Runtime Broker Authentication)
// =============================================================================

// BrokerSecretStore defines broker secret persistence operations.
type BrokerSecretStore interface {
	// CreateBrokerSecret creates a new broker secret record.
	// Returns ErrAlreadyExists if a secret for this broker already exists.
	CreateBrokerSecret(ctx context.Context, secret *BrokerSecret) error

	// GetBrokerSecret retrieves a broker secret by broker ID.
	// Returns ErrNotFound if the secret doesn't exist.
	GetBrokerSecret(ctx context.Context, brokerID string) (*BrokerSecret, error)

	// GetActiveSecrets retrieves all active and deprecated (within grace period) secrets for a broker.
	// This is used during secret rotation to support dual-secret validation.
	// Returns an empty slice if no secrets exist.
	GetActiveSecrets(ctx context.Context, brokerID string) ([]*BrokerSecret, error)

	// UpdateBrokerSecret updates an existing broker secret.
	// Returns ErrNotFound if the secret doesn't exist.
	UpdateBrokerSecret(ctx context.Context, secret *BrokerSecret) error

	// DeleteBrokerSecret removes a broker secret.
	// Returns ErrNotFound if the secret doesn't exist.
	DeleteBrokerSecret(ctx context.Context, brokerID string) error

	// CreateJoinToken creates a new join token for broker registration.
	// Returns ErrAlreadyExists if a token for this broker already exists.
	CreateJoinToken(ctx context.Context, token *BrokerJoinToken) error

	// UpsertJoinToken stores a join token for token.BrokerID, replacing any
	// existing token for that broker (one token per broker). replaced reports
	// whether a token for the broker already existed.
	UpsertJoinToken(ctx context.Context, token *BrokerJoinToken) (replaced bool, err error)

	// ConsumeJoinToken deletes the join token with the given hash, but only
	// if it belongs to brokerID and expires after now, in a single
	// statement. It returns nil when a token was deleted and ErrNotFound
	// otherwise, so exactly one of several concurrent callers succeeds.
	ConsumeJoinToken(ctx context.Context, tokenHash, brokerID string, now time.Time) error

	// DeleteExpiredJoinToken deletes the join token with the given hash, but
	// only if it has expired at now, in a single statement. It returns
	// ErrNotFound when no row matched. A token issued later for the same
	// broker has a different hash and is never removed.
	DeleteExpiredJoinToken(ctx context.Context, tokenHash string, now time.Time) error

	// GetJoinToken retrieves a join token by token hash.
	// Returns ErrNotFound if the token doesn't exist.
	GetJoinToken(ctx context.Context, tokenHash string) (*BrokerJoinToken, error)

	// GetJoinTokenByBrokerID retrieves a join token by broker ID.
	// Returns ErrNotFound if the token doesn't exist.
	GetJoinTokenByBrokerID(ctx context.Context, brokerID string) (*BrokerJoinToken, error)

	// DeleteJoinToken removes a join token by broker ID.
	// Returns ErrNotFound if the token doesn't exist.
	DeleteJoinToken(ctx context.Context, brokerID string) error

	// CleanExpiredJoinTokens removes all expired join tokens and returns how
	// many were removed.
	CleanExpiredJoinTokens(ctx context.Context) (int, error)

	// DeleteOrphanBrokerCredentials removes, in one transaction, every broker
	// secret and join token whose broker ID has no runtime broker row, and
	// returns how many of each were removed. A later row with the same ID
	// then starts without a credential. Idempotent.
	DeleteOrphanBrokerCredentials(ctx context.Context) (secrets, joinTokens int, err error)
}

// =============================================================================
// Notifications (Agent Status Notification System)
// =============================================================================

// NotificationStore manages notification subscriptions and notification records.
type NotificationStore interface {
	// CreateNotificationSubscription creates a new notification subscription.
	CreateNotificationSubscription(ctx context.Context, sub *NotificationSubscription) error

	// GetNotificationSubscription returns a single subscription by ID.
	// Returns ErrNotFound if the subscription doesn't exist.
	GetNotificationSubscription(ctx context.Context, id string) (*NotificationSubscription, error)

	// GetNotificationSubscriptions returns all agent-scoped subscriptions for a watched agent.
	GetNotificationSubscriptions(ctx context.Context, agentID string) ([]NotificationSubscription, error)

	// GetNotificationSubscriptionsByProject returns all subscriptions within a project (any scope).
	GetNotificationSubscriptionsByProject(ctx context.Context, projectID string) ([]NotificationSubscription, error)

	// GetNotificationSubscriptionsByProjectScope returns project-scoped subscriptions
	// (scope='project') for a given project.
	GetNotificationSubscriptionsByProjectScope(ctx context.Context, projectID string) ([]NotificationSubscription, error)

	// GetSubscriptionsForSubscriber returns all subscriptions owned by a subscriber.
	GetSubscriptionsForSubscriber(ctx context.Context, subscriberType, subscriberID string) ([]NotificationSubscription, error)

	// UpdateNotificationSubscriptionTriggers updates the trigger activities of a subscription.
	// Returns ErrNotFound if the subscription doesn't exist.
	UpdateNotificationSubscriptionTriggers(ctx context.Context, id string, triggerActivities []string) error

	// DeleteNotificationSubscription deletes a subscription by ID.
	// Returns ErrNotFound if the subscription doesn't exist.
	DeleteNotificationSubscription(ctx context.Context, id string) error

	// DeleteNotificationSubscriptionsForAgent deletes all subscriptions for a watched agent.
	// No error on zero rows affected.
	DeleteNotificationSubscriptionsForAgent(ctx context.Context, agentID string) error

	// CreateNotification creates a new notification record.
	CreateNotification(ctx context.Context, notif *Notification) error

	// GetNotifications returns notifications for a subscriber.
	// If onlyUnacknowledged is true, only unacknowledged notifications are returned.
	// Results are ordered by created_at DESC.
	GetNotifications(ctx context.Context, subscriberType, subscriberID string, onlyUnacknowledged bool) ([]Notification, error)

	// GetNotificationsByAgent returns notifications for a subscriber filtered by agent ID.
	// If onlyUnacknowledged is true, only unacknowledged notifications are returned.
	// Results are ordered by created_at DESC.
	GetNotificationsByAgent(ctx context.Context, agentID, subscriberType, subscriberID string, onlyUnacknowledged bool) ([]Notification, error)

	// GetNotification returns a single notification by ID.
	// Returns ErrNotFound if the notification doesn't exist.
	GetNotification(ctx context.Context, id string) (*Notification, error)

	// AcknowledgeNotification marks a notification as acknowledged.
	// Returns ErrNotFound if the notification doesn't exist.
	AcknowledgeNotification(ctx context.Context, id string) error

	// UpdateNotificationContent replaces a notification's Message and
	// ResourceID and marks it unacknowledged, so an aggregated
	// notification shows its latest state again. CreatedAt and everything
	// else are kept. Returns ErrNotFound if the notification doesn't exist.
	UpdateNotificationContent(ctx context.Context, id, message, resourceID string) error

	// UpdateNotificationState replaces a notification's Message, ResourceID,
	// and Acknowledged state in place. When acknowledged is false (resurfacing
	// an aggregated notification), CreatedAt is refreshed to now so its
	// relative time reflects the latest resurfacing; when acknowledged is true,
	// CreatedAt is kept unchanged. Returns ErrNotFound if the notification
	// doesn't exist.
	UpdateNotificationState(ctx context.Context, id, message, resourceID string, acknowledged bool) error

	// UpdateNotificationStateIfAcknowledged replaces a notification's Message
	// and ResourceID in place only when its stored Acknowledged flag equals
	// observedAcknowledged, leaving Acknowledged and CreatedAt unchanged.
	// Returns ErrVersionConflict when the row exists with a different
	// Acknowledged state, and ErrNotFound when the row does not exist.
	UpdateNotificationStateIfAcknowledged(ctx context.Context, id, message, resourceID string, observedAcknowledged bool) error

	// AcknowledgeAllNotifications marks all notifications for a subscriber as acknowledged.
	// No error on zero rows affected.
	AcknowledgeAllNotifications(ctx context.Context, subscriberType, subscriberID string) error

	// MarkNotificationDispatched marks a notification as dispatched.
	// Call this only after delivery was at least attempted (success or failure).
	// Do NOT call it when delivery was skipped entirely (e.g. no broker, no
	// dispatcher) — that would silently lose the notification.
	// Returns ErrNotFound if the notification doesn't exist.
	MarkNotificationDispatched(ctx context.Context, id string) error

	// GetLastNotificationStatus returns the status of the most recent notification
	// for a given subscription. Returns ("", nil) if no notifications exist.
	GetLastNotificationStatus(ctx context.Context, subscriptionID string) (string, error)

	// GetLastNotification returns the most recent notification for a given
	// subscription, optionally filtered to a specific agent when agentID is
	// non-empty, or (nil, nil) if no notifications exist.
	GetLastNotification(ctx context.Context, subscriptionID, agentID string) (*Notification, error)

	// ClaimNotificationForDispatch atomically transitions a notification from
	// dispatched=false to dispatched=true, returning claimed=true if this caller
	// won the CAS race. This is the retry-path concurrency primitive: exactly
	// one caller (sweep or broker-connect hook) claims each notification.
	// Returns (false, nil) if the notification is already dispatched or does
	// not exist.
	ClaimNotificationForDispatch(ctx context.Context, id string) (claimed bool, err error)

	// UnmarkNotificationDispatched reverts a claimed notification back to
	// dispatched=false so a future sweep can retry. Used when delivery cannot
	// proceed (no dispatcher, no broker) after an optimistic claim. It reverts
	// only a row with no recorded DispatchOutcome: once another caller (for
	// example a primary dispatch racing a broker-connect drain) has recorded
	// an outcome, the row stays dispatched, so an empty outcome keeps meaning
	// pending or in flight and the notification is not delivered again.
	// reverted reports whether the row was released; (false, nil) means it
	// has an outcome or does not exist.
	//
	// notBefore sets NextAttemptAt, the earliest time the sweep may claim
	// the row again (retry backoff after a failed delivery). A zero
	// notBefore clears it, so the row is eligible at once. The
	// broker-connect drain ignores NextAttemptAt.
	UnmarkNotificationDispatched(ctx context.Context, id string, notBefore time.Time) (reverted bool, err error)

	// RecordNotificationDispatchAttempt atomically increments a
	// notification's DispatchAttempts by one. Callers record an attempt just
	// before each delivery attempt to a subscriber agent; one attempt is one
	// dispatchWithBrokerRetry call in pkg/hub, whose internal deferred-retry
	// loop is not counted separately.
	// Returns ErrNotFound if the notification doesn't exist.
	RecordNotificationDispatchAttempt(ctx context.Context, id string) error

	// SetNotificationDispatchOutcome records a notification's terminal
	// dispatch outcome (NotificationOutcomeDelivered or
	// NotificationOutcomeFailed) and sets dispatched=true, so the sweep does
	// not pick it up again. Concurrent writers keep the most informative
	// outcome: a delivered write applies unless the outcome is already
	// delivered (it replaces failed, since the message did reach the
	// subscriber), and a failed write applies only while no outcome is
	// recorded. applied reports whether this call recorded it; (false, nil)
	// means the write was refused and the recorded outcome is kept.
	//
	// reason (a NotificationReason* value) is stored as DispatchReason with
	// a failed outcome and may be empty. A delivered outcome takes no
	// reason and clears any recorded one.
	// Returns ErrInvalidInput for any other outcome, for an unknown reason,
	// or for a reason given with delivered, and ErrNotFound if the
	// notification doesn't exist.
	SetNotificationDispatchOutcome(ctx context.Context, id string, outcome string, reason string) (applied bool, err error)

	// ExpireStaleAgentNotifications records outcome failed with reason
	// NotificationReasonExpired (and dispatched=true) on every
	// agent-targeted notification created before cutoff that is still
	// pending: dispatched=false and no recorded outcome. A claimed (in
	// flight) row or a row with an outcome is left alone. It applies
	// whatever the subscriber's state, so a notification whose subscriber
	// stays suspended or has no runtime broker does not stay pending
	// forever. Returns how many rows it expired.
	ExpireStaleAgentNotifications(ctx context.Context, cutoff time.Time) (int, error)

	// ListParkedNotificationSubscribers returns the agents that have a
	// parked notification (agent-targeted, dispatched=false) while they are
	// suspended with a suspend_reason in reasons and have no active hold,
	// at most 100, in no particular order, as read in one query. The hub's
	// auto-wake (ptone/scion#7826) wakes them so the notifications can be
	// delivered; the wake re-reads each agent before acting.
	ListParkedNotificationSubscribers(ctx context.Context, reasons []string) ([]Agent, error)

	// GetUndispatchedAgentNotifications returns agent-targeted notifications
	// with dispatched=false.
	//
	// Notifications whose subscriber agent is suspended are not returned:
	// they stay pending (parked) and become eligible again when the agent
	// leaves the suspended phase. A subscriber with an active hold
	// (ptone/scion#7145) is the exception: its notifications are returned
	// whatever its phase, and in sweep mode whatever its RuntimeBrokerID,
	// so the dispatcher drops them (failed, NotificationReasonSubscriberHeld).
	//
	// If brokerID is empty (sweep mode), a 60s grace period is applied so
	// the sweep does not race with an in-flight primary dispatch, only
	// notifications whose subscriber agent has a RuntimeBrokerID (or is
	// held) are returned, and a notification whose NextAttemptAt is in the future
	// (retry backoff) is left out.
	//
	// If brokerID is non-empty (broker-connect fast-path), no grace period
	// or backoff is applied and only notifications whose subscriber agent
	// currently has RuntimeBrokerID == brokerID are returned.
	//
	// Results are ordered by created_at ASC (oldest first), limited to 100.
	GetUndispatchedAgentNotifications(ctx context.Context, brokerID string) ([]Notification, error)

	// PurgeOrphanedNotifications deletes acknowledged notifications whose
	// agent and subscription rows are both gone, and returns how many it
	// deleted. Unacknowledged notifications are kept.
	PurgeOrphanedNotifications(ctx context.Context) (int, error)

	// PurgeStaleNotifications deletes stale notifications in batches and returns
	// how many it deleted:
	//   - When ackedCutoff is non-zero: notifications created before ackedCutoff
	//     that are either acknowledged (preserving non-zero decisions_waiting
	//     high-water marks) or terminal-failed agent notifications.
	//   - When unackedCutoff is non-zero: unacknowledged notifications created
	//     before unackedCutoff (preserving non-zero decisions_waiting high-water
	//     marks).
	PurgeStaleNotifications(ctx context.Context, ackedCutoff, unackedCutoff time.Time) (int, error)

	// CreateSubscriptionTemplate creates a new subscription template.
	CreateSubscriptionTemplate(ctx context.Context, tmpl *SubscriptionTemplate) error

	// GetSubscriptionTemplate returns a template by ID.
	// Returns ErrNotFound if the template doesn't exist.
	GetSubscriptionTemplate(ctx context.Context, id string) (*SubscriptionTemplate, error)

	// ListSubscriptionTemplates returns all templates, optionally filtered by project.
	// Pass empty projectID to include global templates only, or a specific projectID
	// to include both global and project-specific templates.
	ListSubscriptionTemplates(ctx context.Context, projectID string) ([]SubscriptionTemplate, error)

	// DeleteSubscriptionTemplate deletes a template by ID.
	// Returns ErrNotFound if the template doesn't exist.
	DeleteSubscriptionTemplate(ctx context.Context, id string) error
}

// =============================================================================
// Scheduled Events (One-Shot Timers)
// =============================================================================

// ScheduledEventStore manages one-shot scheduled events.
type ScheduledEventStore interface {
	// CreateScheduledEvent creates a new scheduled event.
	CreateScheduledEvent(ctx context.Context, event *ScheduledEvent) error

	// GetScheduledEvent retrieves a scheduled event by ID.
	// Returns ErrNotFound if the event doesn't exist.
	GetScheduledEvent(ctx context.Context, id string) (*ScheduledEvent, error)

	// ListPendingScheduledEvents returns all events with status "pending".
	// Used on startup to load timers into memory.
	ListPendingScheduledEvents(ctx context.Context) ([]ScheduledEvent, error)

	// UpdateScheduledEventStatus updates the status and optional error for an event.
	UpdateScheduledEventStatus(ctx context.Context, id string, status string, firedAt *time.Time, errMsg string) error

	// CompleteFiringScheduledEvent atomically transitions an event in status
	// "firing" to status (for example "fired", "expired", or "failed"), setting
	// fired_at and errMsg, and when scheduleID is non-empty also records the
	// run on that schedule (as RecordScheduleRun does, ignoring a deleted
	// schedule) in the same transaction. Returns true when the event was still
	// in status "firing" and updated, or false (with nil error) when the event
	// did not exist or was no longer in status "firing".
	CompleteFiringScheduledEvent(ctx context.Context, id string, status string, firedAt time.Time, errMsg string, scheduleID string, ranAt time.Time) (bool, error)

	// DeferFiringScheduledEvent atomically transitions an event in status
	// "firing" to "waiting" with retry_count=0, next_retry_at, retry_deadline_at,
	// failure_reason, waiting_broker_id, and errMsg. Returns true when the row
	// was still "firing" and updated, or false when another writer won first.
	DeferFiringScheduledEvent(ctx context.Context, id string, nextRetryAt time.Time, retryDeadlineAt time.Time, failureReason string, waitingBrokerID string, errMsg string) (bool, error)

	// UpdateWaitingScheduledEventRetry updates retry_count, next_retry_at,
	// waiting_broker_id, and errMsg for an event still in status "waiting".
	// Returns true when updated, or false if the event is no longer "waiting".
	UpdateWaitingScheduledEventRetry(ctx context.Context, id string, retryCount int, nextRetryAt time.Time, waitingBrokerID string, errMsg string) (bool, error)

	// CompleteWaitingScheduledEvent atomically transitions an event in status
	// "waiting" to status (fired, failed, skipped, expired, or cancelled),
	// setting fired_at, failure_reason, and errMsg, clearing next_retry_at and
	// waiting_broker_id, and when scheduleID is non-empty (and status is not
	// cancelled) also recording the run on that schedule in the same transaction.
	// Returns true when the event was still "waiting" and updated.
	CompleteWaitingScheduledEvent(ctx context.Context, id string, status string, firedAt time.Time, failureReason string, errMsg string, scheduleID string, ranAt time.Time) (bool, error)

	// SupersedeWaitingScheduledEvents atomically transitions any events for
	// scheduleID in status "waiting" to status "expired" with failure_reason
	// "superseded" and errMsg, clearing next_retry_at and waiting_broker_id,
	// and updates the parent schedule's error stats for each superseded row.
	// Returns the superseded events (ordered oldest fire_at first).
	SupersedeWaitingScheduledEvents(ctx context.Context, scheduleID string, now time.Time, errMsg string) ([]ScheduledEvent, error)

	// ListWaitingScheduledEventsByBroker returns up to limit IDs of events in
	// status "waiting" with waiting_broker_id == brokerID, ordered oldest
	// fire_at first.
	ListWaitingScheduledEventsByBroker(ctx context.Context, brokerID string, limit int) ([]string, error)

	// ListFiringScheduledEvents returns up to limit events in status "firing"
	// whose fired_at (or fire_at when fired_at is nil) is at or before cutoff,
	// ordered oldest-first.
	ListFiringScheduledEvents(ctx context.Context, cutoff time.Time, limit int) ([]ScheduledEvent, error)

	// CancelScheduledEvent marks a pending or waiting event as cancelled.
	// Returns ErrNotFound if the event doesn't exist or is not pending/waiting.
	CancelScheduledEvent(ctx context.Context, id string) error

	// CancelScheduledEventWithReason marks a pending or waiting event as
	// cancelled, clearing next_retry_at and waiting_broker_id, and when reason
	// is not empty, records it as the event's error. Returns ErrNotFound if the
	// event doesn't exist or is no longer pending/waiting.
	CancelScheduledEventWithReason(ctx context.Context, id string, reason string) error

	// ListScheduledEvents returns events matching the filter criteria.
	ListScheduledEvents(ctx context.Context, filter ScheduledEventFilter, opts ListOptions) (*ListResult[ScheduledEvent], error)

	// PurgeOldScheduledEvents removes completed events (excluding pending,
	// firing, and waiting) before cutoff: fired_at before cutoff, or, for an
	// event with no fired_at (a cancelled one), created before cutoff. The
	// scheduled exec run of each removed event is removed in the same
	// transaction, first.
	PurgeOldScheduledEvents(ctx context.Context, cutoff time.Time) (int, error)
}

// ScheduledExecQuotaSnapshot holds the active exec items of a project read
// inside a quota-locked transaction (ptone/scion#7883, ptone/scion#7884).
type ScheduledExecQuotaSnapshot struct {
	PendingEvents   []ScheduledEvent
	ActiveSchedules []Schedule
	// ActiveSchedulesAllKinds counts the project's active recurring
	// schedules of every event type (excluding the schedule being updated),
	// for the hub's per-project recurring schedule cap.
	ActiveSchedulesAllKinds int
}

// ScheduledExecRunStore manages the run records of scheduled exec events
// (ptone/scion#7883, ptone/scion#7884).
type ScheduledExecRunStore interface {
	// CreateScheduledExecRun inserts the run record of an admitted exec
	// event, with Outcome starting (when empty) and FinishedAt nil unless
	// set. Returns ErrAlreadyExists when the event already has a run,
	// ErrScheduledExecEventClosed when the event is not in status fired or
	// expired, or ErrScheduledExecOverlap when ScheduleID is set and another
	// unfinished run of that schedule still holds an unexpired DB lease.
	CreateScheduledExecRun(ctx context.Context, run *ScheduledExecRun) error

	// GetScheduledExecRun returns the run of an event, or ErrNotFound.
	GetScheduledExecRun(ctx context.Context, eventID string) (*ScheduledExecRun, error)

	// ListScheduledExecRunsByEvent returns the runs of the given events that
	// exist, keyed by event ID.
	ListScheduledExecRunsByEvent(ctx context.Context, eventIDs []string) (map[string]ScheduledExecRun, error)

	// ListScheduledExecRunsByFire returns the runs of the given trigger fires
	// that exist, keyed by fire ID.
	ListScheduledExecRunsByFire(ctx context.Context, fireIDs []string) (map[string]ScheduledExecRun, error)

	// MarkScheduledExecRunRunning moves an unfinished run from starting to
	// running. It reports whether the row changed; a finished run, or one
	// already running, is left as is.
	MarkScheduledExecRunRunning(ctx context.Context, eventID string) (bool, error)

	// FinishScheduledExecRun records a run's final outcome with a
	// compare-and-set on FinishedAt IS NULL: the first writer wins and
	// later writers get false with no change. When it wins and
	// fin.EventStatus is set, the event's status and error are written in the
	// same transaction, while the event is still fired or expired; when the
	// run belongs to a recurring schedule, the parent schedule's run counters
	// and last-run fields are updated in the same transaction. When it wins
	// and len(fin.Output) > 0, it inserts the captured output into
	// exec_run_outputs in the same transaction.
	FinishScheduledExecRun(ctx context.Context, fin ScheduledExecRunFinish) (bool, error)

	// GetScheduledExecRunOutput returns the captured output bytes stored for
	// runID in exec_run_outputs, or ErrNotFound when no output row exists.
	// It performs no authorization; callers must enforce their own gate and
	// are constrained by the TestExecOutputReaders allow-list.
	GetScheduledExecRunOutput(ctx context.Context, runID string) ([]byte, error)

	// ListExpiredScheduledExecRuns returns up to limit unfinished runs whose
	// lease ended before now, oldest lease first.
	ListExpiredScheduledExecRuns(ctx context.Context, now time.Time, limit int) ([]ScheduledExecRun, error)

	// ClaimScheduledExecRunsForPoll returns up to limit unfinished runs
	// whose lease has not ended, least recently polled first, skipping the
	// runs of excludeEventIDs, and records now as their last poll in the same
	// transaction, so successive bounded sweeps (on any replica) rotate
	// through every unfinished run.
	ClaimScheduledExecRunsForPoll(ctx context.Context, now time.Time, limit int, excludeEventIDs []string) ([]ScheduledExecRun, error)

	// ListUnadmittedScheduledEvents returns up to limit events of eventType
	// claimed (status fired or expired) before firedBefore that have no exec
	// run: a hub stopped between the claim and the run insert
	// (ptone/scion#7883 P2-R1).
	ListUnadmittedScheduledEvents(ctx context.Context, eventType string, firedBefore time.Time, limit int) ([]ScheduledEvent, error)

	// FailUnadmittedScheduledEvent records event id failed with errMsg only
	// while it still is such an event (and, for a recurring event, records
	// the failed run on its schedule in the same transaction). It reports
	// whether the event changed.
	FailUnadmittedScheduledEvent(ctx context.Context, id, eventType string, firedBefore time.Time, errMsg string) (bool, error)

	// CompleteUnadmittedExecEvent atomically transitions an exec event in
	// status "fired" (or "expired") that has NO scheduled_exec_runs row to
	// status (ScheduledEventSkipped or ScheduledEventFailed) with errMsg, and
	// when scheduleID is non-empty records the corresponding run status on
	// that schedule in the same transaction (ignoring a deleted schedule).
	// Returns true when the event was still unadmitted and updated, or false
	// (with nil error) when the event was already admitted, already completed,
	// or missing.
	CompleteUnadmittedExecEvent(ctx context.Context, id string, status string, errMsg string, scheduleID string, ranAt time.Time) (bool, error)

	// CreateScheduledEventChecked inserts event only after check accepts the
	// active exec items (pending events + active recurring schedules) of the
	// same project and event type (at most limit of each), read in the same
	// transaction under a per-project lock that serializes concurrent authors
	// across replicas. check's error is returned as is and nothing is inserted.
	CreateScheduledEventChecked(ctx context.Context, event *ScheduledEvent, limit int, check func(snap ScheduledExecQuotaSnapshot) error) error

	// CreateScheduleChecked inserts schedule only after check accepts the
	// active exec items (pending events + active recurring schedules) of the
	// same project and event type (at most limit of each), read in the same
	// transaction under a per-project lock that serializes concurrent authors
	// across replicas. check's error is returned as is and nothing is inserted.
	CreateScheduleChecked(ctx context.Context, schedule *Schedule, limit int, check func(snap ScheduledExecQuotaSnapshot) error) error

	// UpdateScheduleChecked updates schedule (as UpdateSchedule) only after
	// check accepts the other active exec items (pending events + active
	// recurring schedules excluding schedule.ID) of the same project and event
	// type (at most limit of each), read in the same transaction under a
	// per-project lock that serializes concurrent authors across replicas.
	UpdateScheduleChecked(ctx context.Context, schedule *Schedule, fields ScheduleFieldMask, prevRevision int, prevRevisionKnown bool, attribution *InitiatorAttribution, limit int, check func(snap ScheduledExecQuotaSnapshot) error) error
}

// =============================================================================
// Recurring Schedules (Cron-Based)
// =============================================================================

// ScheduleStore manages user-defined recurring schedules.
type ScheduleStore interface {
	// CreateSchedule creates a new recurring schedule.
	// Returns ErrAlreadyExists if a schedule with the same project_id+name exists.
	CreateSchedule(ctx context.Context, schedule *Schedule) error

	// GetSchedule retrieves a schedule by ID.
	// Returns ErrNotFound if the schedule doesn't exist.
	GetSchedule(ctx context.Context, id string) (*Schedule, error)

	// ListSchedules returns schedules matching the filter criteria.
	ListSchedules(ctx context.Context, filter ScheduleFilter, opts ListOptions) (*ListResult[Schedule], error)

	// ListActiveZonePrefixedSchedules returns up to limit active schedules,
	// across all projects, whose cron expression starts with a zone prefix
	// (CRON_TZ= or TZ=), ordered by ID and skipping the IDs in excludeIDs.
	// It does not page on created, so it is unaffected by how timestamps are
	// stored. The prefix match may be case-insensitive on some backends;
	// callers must re-check the prefix exactly.
	ListActiveZonePrefixedSchedules(ctx context.Context, limit int, excludeIDs []string) ([]Schedule, error)

	// UpdateSchedule writes the schedule's mutable fields named by `fields`
	// (name, cron_expr, time_zone, event_type, payload, status,
	// next_run_at) from `schedule`; the Status field also writes
	// status_reason from schedule.StatusReason, so a status and its reason
	// are always written together. A field not named in `fields` is left
	// completely untouched in the row, so a struct built from a stale read
	// can never revert a column this call didn't intend to change.
	//
	// The write is ALWAYS conditioned on the schedule's current
	// authorization_revision matching prevRevision (or being NULL, when
	// prevRevisionKnown is false) — the revision the caller read just before
	// building this write — regardless of whether attribution is also being
	// replaced. This closes the same race for every field: a write built
	// from a stale read can never land once a newer, revision-bumping write
	// has landed first.
	//
	// When attribution is non-nil, the same conditional write also replaces
	// schedule.InitiatorAttribution.
	//
	// Returns ErrRevisionConflict when the schedule exists but its revision
	// no longer matches, and ErrNotFound if the schedule itself does not
	// exist.
	UpdateSchedule(ctx context.Context, schedule *Schedule, fields ScheduleFieldMask, prevRevision int, prevRevisionKnown bool, attribution *InitiatorAttribution) error

	// UpdateScheduleStatus updates only the status of a schedule and its
	// status reason (ScheduleStatusReason*; empty clears it).
	// Returns ErrNotFound if the schedule doesn't exist.
	UpdateScheduleStatus(ctx context.Context, id string, status string, reason string) error

	// UpdateScheduleAfterRun updates a schedule after a run completes.
	// Sets last_run_at, next_run_at, run counters, and run status. status is
	// one of ScheduleRunSuccess, ScheduleRunSkipped, or ScheduleRunError (an
	// empty status falls back to ScheduleRunError when errMsg != "", else
	// ScheduleRunSuccess). Only ScheduleRunError increments error_count;
	// ScheduleRunSkipped records last_run_status="skipped" and last_run_error
	// without incrementing error_count.
	UpdateScheduleAfterRun(ctx context.Context, id string, ranAt time.Time, nextRunAt time.Time, status string, errMsg string) error

	// AdvanceScheduleNextRun sets only next_run_at, so a run that takes
	// longer than an evaluator tick is not selected again as due while it
	// runs. RecordScheduleRun records the run when it completes, without
	// changing next_run_at.
	// Returns ErrNotFound if the schedule doesn't exist.
	AdvanceScheduleNextRun(ctx context.Context, id string, nextRunAt time.Time) error

	// RecordScheduleRun records the outcome of a run whose next_run_at was
	// already advanced (AdvanceScheduleNextRun): it never changes
	// next_run_at. status is one of ScheduleRunSuccess, ScheduleRunSkipped,
	// or ScheduleRunError (empty falls back to ScheduleRunError when
	// errMsg != "", else ScheduleRunSuccess). run_count always counts the run;
	// error_count increments only for ScheduleRunError. The last-run fields
	// (last_run_at, status, error) are written only when ranAt is later than
	// the stored last_run_at, so a run that finishes after a newer one does
	// not overwrite the newer outcome.
	// Returns ErrNotFound if the schedule doesn't exist.
	RecordScheduleRun(ctx context.Context, id string, ranAt time.Time, status string, errMsg string) error

	// DeleteSchedule removes a schedule by ID.
	// Returns ErrNotFound if the schedule doesn't exist.
	DeleteSchedule(ctx context.Context, id string) error

	// DeleteSchedulesByProject removes all schedules and their events for a project.
	// Returns the number of schedules deleted.
	DeleteSchedulesByProject(ctx context.Context, projectID string) (int, error)

	// ListDueSchedules returns active schedules whose next_run_at has passed.
	ListDueSchedules(ctx context.Context, now time.Time) ([]Schedule, error)

	// ClaimScheduleWakeFailureNotifyCooldown atomically claims the per-schedule
	// wake-failure notification cooldown when last_wake_failure_notified_at is
	// NULL or <= now-cooldown, updating it to now. Returns true if claimed.
	ClaimScheduleWakeFailureNotifyCooldown(ctx context.Context, scheduleID string, now time.Time, cooldown time.Duration) (bool, error)
}

// =============================================================================
// GCP Service Accounts (GCP Identity for Agents)
// =============================================================================

// GCPServiceAccountStore defines GCP service account persistence operations.
type GCPServiceAccountStore interface {
	// CreateGCPServiceAccount registers a new GCP service account.
	// Returns ErrAlreadyExists if a SA with the same email+scope+scopeID exists.
	CreateGCPServiceAccount(ctx context.Context, sa *GCPServiceAccount) error

	// GetGCPServiceAccount retrieves a GCP service account by ID.
	// Returns ErrNotFound if the SA doesn't exist.
	GetGCPServiceAccount(ctx context.Context, id string) (*GCPServiceAccount, error)

	// UpdateGCPServiceAccount updates a GCP service account record.
	// Returns ErrNotFound if the SA doesn't exist.
	UpdateGCPServiceAccount(ctx context.Context, sa *GCPServiceAccount) error

	// DeleteGCPServiceAccount removes a GCP service account by ID.
	// Returns ErrNotFound if the SA doesn't exist.
	DeleteGCPServiceAccount(ctx context.Context, id string) error

	// ListGCPServiceAccounts returns GCP service accounts matching the filter.
	ListGCPServiceAccounts(ctx context.Context, filter GCPServiceAccountFilter) ([]GCPServiceAccount, error)

	// CountGCPServiceAccounts returns the number of GCP service accounts matching the filter.
	CountGCPServiceAccounts(ctx context.Context, filter GCPServiceAccountFilter) (int, error)
}

// GCPServiceAccountFilter defines criteria for filtering GCP service accounts.
type GCPServiceAccountFilter struct {
	Scope   string // Filter by scope (hub, project, user)
	ScopeID string // Filter by scope ID
	Email   string // Filter by SA email
	Managed *bool  // Filter by managed status (nil = no filter)

	// EmailFold filters by SA email ignoring letter case. GCP service account
	// emails are case-insensitive and not every writer normalizes them, so a
	// check that must find every record for an account uses this rather than
	// Email.
	EmailFold string

	// IncludeHubScoped widens the Scope/ScopeID terms from AND to OR against
	// hub scope: the result is everything the scope terms select, plus every
	// hub-scoped account. Other terms (Email, Managed) still apply to the whole
	// result. It is a no-op when no scope terms are set, since an unscoped list
	// already returns hub-scoped accounts.
	//
	// This exists so that "this project's accounts, plus the hub-wide ones it
	// may use" is a single query. The obvious alternative — list the project,
	// list the hub, concatenate — is wrong in ways that only show up later: the
	// two halves are read at different times, and any pagination or ordering
	// applied afterwards is applied to a set the database never saw as one.
	// Expressing it as one predicate makes the invariant structural rather than
	// a rule each caller has to remember.
	//
	// The hub arm matches on Scope alone and never on ScopeID. That is a
	// project-wide invariant, not a local shortcut: on a hub-scoped record
	// ScopeID is provenance -- which hub instance registered it -- and is never
	// a predicate. The hub ID is derived from config or a hostname hash, so
	// filtering on it would orphan every hub-scoped record the first time a
	// hostname changed, silently, as an empty result.
	IncludeHubScoped bool
}

// =============================================================================
// GitHub App Installations
// =============================================================================

// GitHubInstallationStore defines GitHub App installation persistence operations.
type GitHubInstallationStore interface {
	// CreateGitHubInstallation creates a new GitHub App installation record.
	// Uses installation_id as the natural key — creating an existing one is idempotent (no-op).
	// Ignores installation.TriggerRouting; use SetGitHubInstallationTriggerRoute to manage trigger routing.
	CreateGitHubInstallation(ctx context.Context, installation *GitHubInstallation) error

	// GetGitHubInstallation retrieves a GitHub App installation by installation ID.
	// Returns ErrNotFound if the installation doesn't exist.
	GetGitHubInstallation(ctx context.Context, installationID int64) (*GitHubInstallation, error)

	// UpdateGitHubInstallation updates an existing GitHub App installation.
	// Never modifies trigger_routing; only SetGitHubInstallationTriggerRoute,
	// DeleteGitHubInstallationTriggerRoute, and DeleteGitHubTriggerRoutesByProject do.
	// Returns ErrNotFound if the installation doesn't exist.
	UpdateGitHubInstallation(ctx context.Context, installation *GitHubInstallation) error

	// DeleteGitHubInstallation removes a GitHub App installation by installation ID.
	// Returns ErrNotFound if the installation doesn't exist.
	DeleteGitHubInstallation(ctx context.Context, installationID int64) error

	// ListGitHubInstallations returns all GitHub App installations matching the filter.
	ListGitHubInstallations(ctx context.Context, filter GitHubInstallationFilter) ([]GitHubInstallation, error)

	// GetInstallationForRepository returns an active GitHub App installation
	// that covers the given repository (owner/repo format).
	// Returns ErrNotFound if no matching active installation exists.
	GetInstallationForRepository(ctx context.Context, repoFullName string) (*GitHubInstallation, error)

	// SetGitHubInstallationTriggerRoute sets or replaces the primary-project
	// trigger routing entry for repoFullName (stored under its lowercased key)
	// on installationID. Returns ErrNotFound if the installation does not exist.
	SetGitHubInstallationTriggerRoute(ctx context.Context, installationID int64, repoFullName string, route GitHubTriggerRoute) error

	// DeleteGitHubInstallationTriggerRoute removes the primary-project trigger
	// routing entry for repoFullName (case-insensitive) on installationID.
	// Returns (true, nil) if an entry was removed, (false, nil) if none was
	// present, or ErrNotFound if the installation does not exist.
	DeleteGitHubInstallationTriggerRoute(ctx context.Context, installationID int64, repoFullName string) (bool, error)

	// DeleteGitHubTriggerRoutesByProject removes every trigger_routing entry
	// whose primary_project_id equals projectID across all installations,
	// returning the number of removed entries.
	DeleteGitHubTriggerRoutesByProject(ctx context.Context, projectID string) (int, error)
}

// GitHubInstallationFilter defines criteria for filtering GitHub App installations.
type GitHubInstallationFilter struct {
	AccountLogin string // Filter by GitHub account login
	Status       string // Filter by status (active, suspended, deleted)
	AppID        int64  // Filter by app ID
}

// =============================================================================
// Messages (Bidirectional Human-Agent Messaging)
// =============================================================================

// MessageStore manages persisted structured messages.
type MessageStore interface {
	// CreateMessage persists a new message.
	CreateMessage(ctx context.Context, msg *Message) error

	// GetMessage returns a single message by ID.
	// Returns ErrNotFound if the message doesn't exist.
	GetMessage(ctx context.Context, id string) (*Message, error)

	// GetMessageByDelegateRequestKey returns the persisted message bound to
	// an owner-scoped delegate request key ("<owner_user_id>:<request_id>").
	// Returns ErrNotFound if no message exists for that key.
	GetMessageByDelegateRequestKey(ctx context.Context, delegateRequestKey string) (*Message, error)

	// GetMessagesByIDs retrieves messages by a list of IDs.
	// Returns only messages that exist; missing IDs are silently skipped.
	// The returned map is keyed by message ID.
	GetMessagesByIDs(ctx context.Context, ids []string) (map[string]*Message, error)

	// ListMessages returns messages matching the given filter.
	// Results are ordered by created_at DESC.
	ListMessages(ctx context.Context, filter MessageFilter, opts ListOptions) (*ListResult[Message], error)

	// LatestMessagesByConversationIDs returns, for each conversation ID, the
	// newest message with that conversation_id matching opts, using the
	// ListMessages order (created DESC, then id DESC). Conversations with no
	// matching message are absent from the map. Malformed conversation IDs
	// are rejected with an error, as ListMessages rejects them.
	LatestMessagesByConversationIDs(ctx context.Context, conversationIDs []string, opts LatestMessageOptions) (map[string]*Message, error)

	// MarkMessageRead marks a message as read.
	// Returns ErrNotFound if the message doesn't exist.
	MarkMessageRead(ctx context.Context, id string) error

	// MarkAllMessagesRead marks all messages for a recipient as read.
	MarkAllMessagesRead(ctx context.Context, recipientID string) error

	// SetMessageConversationID updates the conversation_id on an existing
	// message. Used by the Phase 4 backfill to link legacy messages to
	// Conversation records. Returns ErrNotFound if the message doesn't exist.
	SetMessageConversationID(ctx context.Context, messageID, conversationID string) error

	// CountUnbackfilledMessages returns the number of messages with an empty
	// conversation_id for the given project. When projectID is empty, counts
	// across all projects.
	CountUnbackfilledMessages(ctx context.Context, projectID string) (int, error)

	// CountUnreachableUnbackfilledMessages returns the number of messages with
	// a NULL conversation_id whose project_id does not reference an existing
	// project row. These messages are permanently unattributable by the
	// per-project backfill because ListProjects will never return their
	// project (DEF-111: the projects table hard-deletes).
	//
	// This count is used to split the residual attribution report into
	// reachable (actionable) and unreachable (expected, stable) buckets,
	// so that a permanent non-zero count of orphaned messages does not
	// create alarm fatigue by firing a WARN on every boot forever.
	//
	// DEPENDENCY: correct only because ListProjects (empty ProjectFilter)
	// applies no unconditional filter, so it returns every row in projects
	// and NOT EXISTS is its exact complement. An unconditional filter added
	// to ListProjects would silently break this invariant.
	//
	// GATE (M7, DEF-112): TestReachableCountConsistency_DEF112 enforces
	// this invariant by asserting the counter's reachable count equals
	// the sum of per-project counts over ListProjects. A divergence
	// (e.g. an unconditional filter added to ListProjects) turns that
	// test red.
	CountUnreachableUnbackfilledMessages(ctx context.Context) (int, error)

	// ConversationHeadSeq returns the current last_message_seq of a conversation.
	// Returns ErrNotFound if the conversation does not exist.
	ConversationHeadSeq(ctx context.Context, conversationID string) (int64, error)

	// MessageConversationSeq returns the conversation_seq of a specific message
	// within the given conversation. Returns ErrNotFound if the message does not
	// exist in that conversation or has no assigned sequence.
	MessageConversationSeq(ctx context.Context, conversationID, messageID string) (int64, error)

	// ListConversationFeed returns messages in a conversation with
	// conversation_seq strictly greater than q.AfterSeq, up to the current
	// conversation head, filtered by q.Filter in SQL and ordered ascending by
	// conversation_seq. Reaction-notice dispatch rows are excluded across all
	// filters. Fan-out duplicates (fanout_copy=true) are excluded for others
	// and all filters, while addressed retains them (since the group primary
	// is addressed to the conversation rather than the mentioned agent) and
	// sole-copy mentions (fanout_copy=false) remain visible across all filters.
	ListConversationFeed(ctx context.Context, q ConversationFeedQuery) (ConversationFeedPage, error)
}

// =============================================================================
// Maintenance Operations (Admin Maintenance Panel)
// =============================================================================

// MaintenanceStore defines storage operations for maintenance tasks.
type MaintenanceStore interface {
	// ListMaintenanceOperations returns all registered operations and migrations.
	ListMaintenanceOperations(ctx context.Context) ([]MaintenanceOperation, error)

	// GetMaintenanceOperation returns a single operation by key.
	GetMaintenanceOperation(ctx context.Context, key string) (*MaintenanceOperation, error)

	// UpdateMaintenanceOperation updates an operation's status and result fields.
	UpdateMaintenanceOperation(ctx context.Context, op *MaintenanceOperation) error

	// ClaimMaintenanceOperationRunning atomically transitions a maintenance
	// operation to "running", recording startedBy, claimed_by_instance
	// (instanceID) and startedAt, only if its current status is not "running"
	// (and, when allowCompleted is false, not "completed"). Returns
	// ErrVersionConflict if the operation exists in a status that precludes
	// starting, or ErrNotFound if key does not exist.
	ClaimMaintenanceOperationRunning(ctx context.Context, key, startedBy, instanceID string, startedAt time.Time, allowCompleted bool) error

	// FinishMaintenanceOperation conditionally records the terminal outcome of
	// a running maintenance operation only if it is still "running" and owned
	// by ownerInstanceID, clearing claimed_by_instance. Returns
	// ErrVersionConflict if the claim was reclaimed or already finished, or
	// ErrNotFound if key does not exist.
	FinishMaintenanceOperation(ctx context.Context, op *MaintenanceOperation, ownerInstanceID string) error

	// CreateMaintenanceRun inserts a new run record.
	CreateMaintenanceRun(ctx context.Context, run *MaintenanceOperationRun) error

	// UpdateMaintenanceRun updates a run's status, result, and log.
	UpdateMaintenanceRun(ctx context.Context, run *MaintenanceOperationRun) error

	// UpdateRunningMaintenanceRun conditionally updates an in-progress run's
	// result and log only if it is still "running" and owned by
	// ownerInstanceID, without modifying status, completed_at, or
	// claimed_by_instance. Returns ErrVersionConflict if the claim was
	// reclaimed or the run is no longer running, or ErrNotFound if the run
	// does not exist.
	UpdateRunningMaintenanceRun(ctx context.Context, run *MaintenanceOperationRun, ownerInstanceID string) error

	// MarkMaintenanceRunRestarting conditionally transitions a maintenance run
	// from "running" to "restarting" only if it is still "running" and owned by
	// ownerInstanceID, updating result and log while keeping
	// claimed_by_instance. Returns ErrVersionConflict if the claim was
	// reclaimed or the run is no longer running, or ErrNotFound if the run
	// does not exist.
	MarkMaintenanceRunRestarting(ctx context.Context, run *MaintenanceOperationRun, ownerInstanceID string) error

	// FinishMaintenanceRun conditionally records the terminal outcome of an
	// in-flight ("running" or "restarting") maintenance run only if it is still
	// owned by ownerInstanceID, clearing claimed_by_instance. Returns
	// ErrVersionConflict if the claim was reclaimed or already finished, or
	// ErrNotFound if the run does not exist.
	FinishMaintenanceRun(ctx context.Context, run *MaintenanceOperationRun, ownerInstanceID string) error

	// GetMaintenanceRun returns a single run by ID.
	GetMaintenanceRun(ctx context.Context, id string) (*MaintenanceOperationRun, error)

	// ListMaintenanceRuns returns runs for a given operation key, ordered by started_at DESC.
	ListMaintenanceRuns(ctx context.Context, operationKey string, limit int) ([]MaintenanceOperationRun, error)

	// AbortRunningMaintenanceOps transitions stalled "running" operation runs
	// to "failed" and resets stalled "running" migrations to "pending",
	// skipping rows whose claiming hub instance is still live according to
	// hub_instances (stopped_at IS NULL and now - last_seen <= staleAfter on
	// the store clock, or owner == selfID). Rows with an empty owner (claimed
	// by an older binary) are treated as live only while some live hub
	// instance other than selfID lacks api.HubInstanceFeatureMaintenanceClaimOwnerV1
	// (including rows with missing or unparseable stats). Each update is
	// conditional on the claimed_by_instance value read and clears it. A run's
	// JSON-object Result keeps its keys and gains "error" and "aborted": true;
	// any other Result is replaced by the abort error. A Result written while
	// the abort runs is not overwritten.
	AbortRunningMaintenanceOps(ctx context.Context, selfID string, staleAfter time.Duration) (MaintenanceAbortResult, error)
}

// =============================================================================
// Project Sync State (Workspace Sync Metadata)
// =============================================================================

// ProjectSyncStateStore manages sync metadata for project workspace synchronization.
type ProjectSyncStateStore interface {
	// UpsertProjectSyncState creates or updates sync state for a project (optionally per broker).
	UpsertProjectSyncState(ctx context.Context, state *ProjectSyncState) error

	// GetProjectSyncState retrieves sync state for a project and optional broker.
	// Pass empty brokerID for hub-managed project state.
	// Returns ErrNotFound if no sync state exists.
	GetProjectSyncState(ctx context.Context, projectID, brokerID string) (*ProjectSyncState, error)

	// ListProjectSyncStates returns all sync states for a project (across all brokers).
	ListProjectSyncStates(ctx context.Context, projectID string) ([]ProjectSyncState, error)

	// DeleteProjectSyncState removes sync state for a project and optional broker.
	// Returns ErrNotFound if the state doesn't exist.
	DeleteProjectSyncState(ctx context.Context, projectID, brokerID string) error

	// DeleteProjectSyncStatesByProject removes all sync states for a project.
	// Returns the number of states deleted.
	DeleteProjectSyncStatesByProject(ctx context.Context, projectID string) (int, error)
}

// =============================================================================
// Lifecycle Hooks (Configurable Agent Lifecycle Hooks)
// =============================================================================

// LifecycleHookStore defines lifecycle-hook persistence operations.
type LifecycleHookStore interface {
	// CreateLifecycleHook creates a new lifecycle hook record.
	// Returns ErrAlreadyExists if a hook with the same ID exists.
	CreateLifecycleHook(ctx context.Context, hook *LifecycleHook) error

	// GetLifecycleHook retrieves a lifecycle hook by ID.
	// Returns ErrNotFound if the hook doesn't exist.
	GetLifecycleHook(ctx context.Context, id string) (*LifecycleHook, error)

	// UpdateLifecycleHook updates an existing lifecycle hook.
	// Uses optimistic locking via StateVersion.
	// Returns ErrNotFound if the hook doesn't exist.
	// Returns ErrVersionConflict if the version doesn't match.
	UpdateLifecycleHook(ctx context.Context, hook *LifecycleHook) error

	// DeleteLifecycleHook removes a lifecycle hook by ID.
	// Returns ErrNotFound if the hook doesn't exist.
	DeleteLifecycleHook(ctx context.Context, id string) error

	// ListLifecycleHooks returns lifecycle hooks matching the filter criteria.
	ListLifecycleHooks(ctx context.Context, filter LifecycleHookFilter, opts ListOptions) (*ListResult[LifecycleHook], error)

	// CompareAndSetHookPhase atomically records newPhase as the last-processed
	// phase for an agent's lifecycle-hook evaluation. It returns changed=true
	// ONLY when the stored phase actually differed from newPhase (or no row
	// existed yet). This is used for HA transition de-duplication: across
	// multiple hub instances the single instance whose CAS succeeds "wins" and
	// fires hooks; all others see changed=false and skip.
	CompareAndSetHookPhase(ctx context.Context, agentID, newPhase string) (changed bool, err error)

	// DeleteHookPhase removes the stored last-processed phase for an agent.
	// Called on terminal phases (stopped/error) and agent deletion to prevent
	// unbounded growth. No error is returned if the row does not exist.
	DeleteHookPhase(ctx context.Context, agentID string) error

	// DeleteLifecycleHooksByScope removes all lifecycle hooks for a scope.
	// Returns the number of hooks deleted.
	DeleteLifecycleHooksByScope(ctx context.Context, scopeType string, scopeID string) (int, error)
}

// LifecycleHookFilter defines criteria for filtering lifecycle hooks.
type LifecycleHookFilter struct {
	ScopeType string // Filter by scope type (hub, project)
	ScopeID   string // Filter by scope ID
	Trigger   string // Filter by trigger (running, suspended, stopped, error, halted)
	Enabled   *bool  // Filter by enabled status (nil = no filter)
}

// =============================================================================
// Skills (Skill Bank)
// =============================================================================

// SkillStore defines skill-related persistence operations.
type SkillStore interface {
	CreateSkill(ctx context.Context, skill *Skill) error
	GetSkill(ctx context.Context, id string) (*Skill, error)
	GetSkillBySlug(ctx context.Context, slug, scope, scopeID string) (*Skill, error)
	UpdateSkill(ctx context.Context, skill *Skill) error
	DeleteSkill(ctx context.Context, id string) error
	// PurgeSkill hard-deletes a skill row and all of its versions regardless of
	// version status. Used by import rollback so a failed import leaves no
	// archived skill or published version residue.
	PurgeSkill(ctx context.Context, id string) error
	ListSkills(ctx context.Context, filter SkillFilter, opts ListOptions) (*ListResult[Skill], error)

	CreateSkillVersion(ctx context.Context, version *SkillVersion) error
	GetSkillVersion(ctx context.Context, id string) (*SkillVersion, error)
	GetSkillVersionByNumber(ctx context.Context, skillID, version string) (*SkillVersion, error)
	ListSkillVersions(ctx context.Context, skillID string, filter SkillVersionFilter, opts ListOptions) (*ListResult[SkillVersion], error)
	UpdateSkillVersion(ctx context.Context, version *SkillVersion) error
	DeleteSkillVersion(ctx context.Context, id string) error

	ResolveSkillVersion(ctx context.Context, skillID, constraint string) (*SkillVersion, error)

	IncrementSkillVersionDownloadCount(ctx context.Context, versionID string) error
}

// SkillVersionFilter defines criteria for listing a skill's versions.
type SkillVersionFilter struct {
	// Statuses, when non-empty, restricts results to versions in one of
	// these statuses. It is applied in the store query, before LIMIT and
	// TotalCount. Empty means every status.
	Statuses []string
}

// SkillFilter defines criteria for filtering skills.
type SkillFilter struct {
	Name    string
	Scope   string
	ScopeID string
	OwnerID string
	Status  string
	Search  string
	Tags    []string

	// AccessScope, when non-nil, restricts results to the read boundary
	// established by ptone/scion#1901. It is applied in the store query
	// before LIMIT/cursor pagination (and before TotalCount) so that
	// out-of-scope rows can never crowd a caller's own rows out of a page,
	// and so TotalCount reflects only rows the caller may actually see. A
	// nil AccessScope applies no restriction — used for the hub-admin/
	// super-admin bypass, which sees every skill unfiltered.
	AccessScope *SkillAccessScope
}

// SkillAccessScope narrows a skill query to the rows a specific caller may
// read, mirroring the ptone/scion#1901 and ptone/scion#1903 rulings —
// creation scope is the only read boundary; visibility does not widen it:
//   - IncludeHubScope: hub-scoped (global) skills are visible to any
//     authenticated caller.
//   - CallerID: a user-scoped skill is visible only when its ScopeID equals
//     CallerID (the owning user; for an agent caller, its creator).
//   - ProjectIDs: a project-scoped skill is visible only when its ScopeID is
//     one of these (the caller's project memberships).
//   - AllProjects: every project-scoped skill matches, in any project.
type SkillAccessScope struct {
	IncludeHubScope bool
	CallerID        string
	ProjectIDs      []string
	// AllProjects matches project-scoped skills in every project. It is
	// for hub-boundary list callers whose project admission is decided per
	// row after the query: the agent delegated credential's list
	// (.design/agent-delegation.md §11.8), and bearer lists that reuse it.
	// It is never set on agent-principal paths (agentSkillAccessScope), and
	// it adds no hub-scoped or user-scoped skill. The default is false.
	AllProjects bool
}

// =============================================================================
// Skill Registries (Hub-to-Hub Federation)
// =============================================================================

// SkillRegistryStore defines skill registry persistence operations.
type SkillRegistryStore interface {
	CreateSkillRegistry(ctx context.Context, registry *SkillRegistry) error
	GetSkillRegistry(ctx context.Context, id string) (*SkillRegistry, error)
	GetSkillRegistryByName(ctx context.Context, name string) (*SkillRegistry, error)
	UpdateSkillRegistry(ctx context.Context, registry *SkillRegistry) error
	DeleteSkillRegistry(ctx context.Context, id string) error
	ListSkillRegistries(ctx context.Context, opts ListOptions) (*ListResult[SkillRegistry], error)
	PinSkillHash(ctx context.Context, registryID string, uri string, hash string) error
	UnpinSkillHash(ctx context.Context, registryID string, uri string) error
	GetPinnedHash(ctx context.Context, registryID string, uri string) (string, error)
	ListPinnedHashes(ctx context.Context, registryID string) (map[string]string, error)
}

// =============================================================================
// Hub Settings (Two-Tier Settings Architecture)
// =============================================================================

// =============================================================================
// Skill Injections (Injected-Skills List)
// =============================================================================

// SkillInjectionStore defines persistence operations for the injected-skills
// list scoped to a project or user.
type SkillInjectionStore interface {
	// ListSkillInjections returns all skill injections for the given scope+scopeID,
	// ordered by sort_order ascending.
	ListSkillInjections(ctx context.Context, scope, scopeID string) ([]SkillInjection, error)

	// AddSkillInjection creates a new skill injection entry.
	// If si.ID is empty, an ID is auto-generated and written back to si.ID on
	// success. Callers that need a stable ID before the call can pre-populate
	// si.ID with any valid UUID string.
	// Returns ErrAlreadyExists if an entry with the same (scope, scope_id, skill_uri) already exists.
	AddSkillInjection(ctx context.Context, si *SkillInjection) error

	// UpdateSkillInjection updates the mutable fields of a skill injection entry.
	// Returns ErrNotFound if the entry with the given ID does not exist.
	UpdateSkillInjection(ctx context.Context, si *SkillInjection) error

	// RemoveSkillInjection deletes a skill injection entry by ID.
	// Returns ErrNotFound if the entry doesn't exist.
	RemoveSkillInjection(ctx context.Context, id string) error

	// SetSkillInjections atomically replaces the full list for a scope+scopeID.
	// All existing entries for (scope, scopeID) are deleted and the new entries
	// are inserted in a single transaction. SortOrder is taken from each entry;
	// callers should set it before calling (handlers default to request position).
	// Phase 3 note: provisioner integration will call this with []SkillInjection
	// constructed from the merged hub+project+user lists.
	SetSkillInjections(ctx context.Context, scope, scopeID string, entries []SkillInjection, createdBy string) error

	// DeleteSkillInjectionsByScope removes all skill injection entries for the
	// given scope+scopeID. Used during project or user deletion to cascade-clean
	// rows that have no FK cascade. Returns the number of rows deleted.
	DeleteSkillInjectionsByScope(ctx context.Context, scope, scopeID string) (int, error)

	// ListProgenySkillInjections returns user-scoped skill injections with
	// allowProgeny=true whose createdBy is in the given set of ancestor IDs.
	ListProgenySkillInjections(ctx context.Context, ancestorIDs []string) ([]SkillInjection, error)
}

// HubSettingsRevisionSection is the reserved hub_settings row that holds
// the operational-settings revision: a counter in its revision column,
// with the value {}. Every write (upsert or delete) of an operational
// section (a section registered in opsettings) bumps it in the same
// transaction, so it only grows, and ListHubSettings returns it with the
// section rows in one read: a reader gets values and the revision that
// matches them. Rows of other sections (migration markers, caches) do not
// bump it. The row is created by the first bump; without it the revision
// is 0. Callers cannot write or delete it.
//
// The hub uses the revision to order settings applies (a snapshot older
// than the last one applied is skipped). It is the shared mechanism for a
// revision-checked save precondition as well; such a precondition must
// compare against this stored row inside the write transaction (for
// example after locking it), not against a cached copy.
const HubSettingsRevisionSection = "_settings_revision"

// HubSettingRevisionDeleter is an optional HubSettingStore method: a
// delete that also returns the operational-settings revision its own
// transaction bumped to (0 when the section is not operational), as
// UpsertHubSetting does in HubSetting.SettingsRevision. It is a separate
// interface so that DeleteHubSetting keeps its signature for its many
// callers. The Ent-backed store (and the composite store the hub server
// runs on) implements it; a store without it makes the hub re-read the
// settings after a delete instead.
type HubSettingRevisionDeleter interface {
	DeleteHubSettingRevision(ctx context.Context, section string) (int64, error)
}

// HubSettingWrite is one section write of a guarded batch
// (HubSettingGuardedBatchWriter). ExpectedRevision has UpsertHubSetting's
// meaning: -1 unconditional, 0 create-only, >0 the current revision. A
// Delete write removes the row instead (Value unused): the row must exist,
// at ExpectedRevision unless that is -1 (a missing row is then
// ErrNotFound), and its returned HubSetting has only Section and
// SettingsRevision set.
type HubSettingWrite struct {
	Section          string
	Value            json.RawMessage
	ExpectedRevision int64
	Delete           bool
}

// HubSettingGuardedBatchWriter is an optional HubSettingStore method: write
// several sections in one transaction, guarded by the revisions of other
// sections the caller read to validate the write. Guarded batches are
// serialized against each other (on Postgres by a transaction-scoped
// advisory lock, which also covers a read section with no row), every
// existing written and read row is locked, and all are compared inside the
// transaction: a read section must still be at its given revision (0: it
// must not exist), and each write's ExpectedRevision must hold. Any
// mismatch returns ErrRevisionConflict and writes nothing. The
// operational-settings revision is bumped once for the batch and returned
// in every row's SettingsRevision. A section may appear once, as a write
// or as a read; HubSettingsRevisionSection may not appear. The rows are
// returned in the order of writes.
type HubSettingGuardedBatchWriter interface {
	UpsertHubSettingsGuarded(ctx context.Context, writes []HubSettingWrite, reads map[string]int64,
		updatedBy, origin string) ([]HubSetting, error)
}

// HubSettingStore defines persistence operations for operational hub settings.
// Each setting is a section (e.g. "access", "telemetry") with a JSON value.
type HubSettingStore interface {
	// GetHubSetting retrieves a hub setting by section name.
	// Returns ErrNotFound if the section doesn't exist.
	GetHubSetting(ctx context.Context, section string) (*HubSetting, error)

	// ListHubSettings returns all hub settings, the
	// HubSettingsRevisionSection row included when it exists, in one read.
	ListHubSettings(ctx context.Context) ([]HubSetting, error)

	// UpsertHubSetting creates or updates a hub setting with CAS semantics.
	//   expectedRevision == 0:  create-only; returns ErrRevisionConflict if the section already exists.
	//   expectedRevision == -1: unconditional upsert (used for seeding). A create that loses a
	//                           concurrent create of the same section is retried a bounded number
	//                           of times; if every attempt loses, it returns a wrapped
	//                           ErrRevisionConflict. Other errors (a different constraint
	//                           error included) are returned as they are.
	//   expectedRevision > 0:   CAS update; returns ErrRevisionConflict if current revision != expectedRevision.
	// origin must be "seeded" or "managed" — seed-writes pass "seeded", admin-PUT writes pass "managed".
	// A write of an operational section bumps the HubSettingsRevisionSection
	// revision in the same transaction and returns it in SettingsRevision.
	// Writing HubSettingsRevisionSection itself is refused.
	UpsertHubSetting(ctx context.Context, section string, value json.RawMessage,
		updatedBy string, expectedRevision int64, origin string) (*HubSetting, error)

	// DeleteHubSetting removes a hub setting by section name.
	// Returns ErrNotFound if the section doesn't exist. Deleting an
	// operational section bumps the HubSettingsRevisionSection revision in
	// the same transaction; deleting HubSettingsRevisionSection is refused.
	DeleteHubSetting(ctx context.Context, section string) error

	// BackfillOrigin sets the origin column for existing rows that predate
	// the origin field. Rows with updated_by="seed" get origin="seeded";
	// all other non-_meta rows get origin="managed". Idempotent.
	BackfillOrigin(ctx context.Context) error
}

// BrokerSettingStore defines persistence operations for general per-broker
// settings (ptone/scion#2061 P2, ptone/scion#2177). One row per broker holds
// a BrokerSettings document; see pkg/hub/brokersettings for the key
// registry that validates and authorizes writes to individual keys.
type BrokerSettingStore interface {
	// GetBrokerSettings retrieves brokerID's settings document.
	// Returns ErrNotFound if the broker has no settings row.
	GetBrokerSettings(ctx context.Context, brokerID string) (*BrokerSettingsRecord, error)

	// PutBrokerSettings replaces brokerID's settings document with CAS
	// semantics.
	//   expectedRevision == 0: create-only; returns ErrRevisionConflict if a row already exists.
	//   expectedRevision > 0:  CAS update; returns ErrRevisionConflict if the current revision differs.
	PutBrokerSettings(ctx context.Context, brokerID string, settings BrokerSettings,
		expectedRevision int64, updatedBy string) (*BrokerSettingsRecord, error)

	// DeleteBrokerSettings removes brokerID's settings row, if any. It is a
	// no-op (not an error) when no row exists, so it is safe to call
	// unconditionally from DeleteRuntimeBroker.
	DeleteBrokerSettings(ctx context.Context, brokerID string) error
}

// =============================================================================
// Agent Session Metrics (Hub Metrics Reporting)
// =============================================================================

// AgentSessionMetricsStore defines operations for agent session metrics.
type AgentSessionMetricsStore interface {
	// CreateAgentSessionMetrics creates a new session metrics record. The
	// store keeps one record per agent, session ID and StartedAt (one
	// segment of a session; a session resumed with the same ID starts a new
	// segment): when one exists, it is left unchanged, m.ID and m.CreatedAt
	// are set from it, and ErrAlreadyExists is returned.
	CreateAgentSessionMetrics(ctx context.Context, m *AgentSessionMetrics) error

	// GetAgentSessionMetrics retrieves a session metrics record by ID.
	// Returns ErrNotFound if the record doesn't exist.
	GetAgentSessionMetrics(ctx context.Context, id string) (*AgentSessionMetrics, error)

	// ListAgentSessionMetricsByAgent returns all session metrics for an agent,
	// ordered by started_at DESC.
	ListAgentSessionMetricsByAgent(ctx context.Context, agentID string) ([]*AgentSessionMetrics, error)

	// ListAgentSessionMetricsByProject returns all session metrics for a project,
	// ordered by started_at DESC.
	ListAgentSessionMetricsByProject(ctx context.Context, projectID string) ([]*AgentSessionMetrics, error)

	// AggregateByAgent returns SQL-level aggregate totals for an agent's sessions.
	AggregateByAgent(ctx context.Context, agentID string) (*AgentSessionMetricsAggregates, error)

	// AggregateByProject returns SQL-level aggregate totals for a project's sessions.
	AggregateByProject(ctx context.Context, projectID string) (*AgentSessionMetricsAggregates, error)

	// CountDistinctAgentsByProject returns the number of distinct agents with
	// session metrics in a project.
	CountDistinctAgentsByProject(ctx context.Context, projectID string) (int, error)

	// CountSessionMetrics computes exact distinct session counts
	// (COUNT(DISTINCT (agent_id, session_id))) over [Since, Until], optionally
	// returning distinct (agent_id, session_id, started_at) rows for
	// timezone-aware per-day deduplication.
	CountSessionMetrics(ctx context.Context, q SessionMetricsCountQuery) (*SessionMetricsCountResult, error)

	// PurgeConvertedAgentSessionMetrics deletes up to batchSize rows from
	// agent_session_metrics where converted_at IS NOT NULL and
	// started_at < cutoff, oldest first. Unconverted rows (converted_at IS
	// NULL) are never deleted. Returns ErrInvalidInput if batchSize <= 0.
	PurgeConvertedAgentSessionMetrics(ctx context.Context, cutoff time.Time, batchSize int) (int64, error)
}

// SessionMetricsCountQuery scopes distinct session counts over agent_session_metrics.
type SessionMetricsCountQuery struct {
	Since         time.Time
	Until         time.Time
	ProjectID     string
	IncludeEvents bool
	// Limit bounds the number of session start rows returned when IncludeEvents
	// is true (0 uses the store default). TotalSessions is always exact.
	Limit int
}

// SessionStartRef identifies one session segment start timestamp for
// timezone-aware daily session deduplication.
type SessionStartRef struct {
	AgentID   string
	SessionID string
	StartedAt time.Time
}

// SessionMetricsCountResult holds exact distinct session counts over a window.
// TotalSessions is COUNT(DISTINCT (agent_id, session_id)) over [Since, Until]
// and is never derived by summing per-bucket counts.
type SessionMetricsCountResult struct {
	TotalSessions int64
	Sessions      []SessionStartRef
	// Truncated is true when session start rows exceeded Limit (newest retained).
	Truncated bool
}

// =============================================================================
// Conversations (Multi-Party Messaging)
// =============================================================================

// ConversationStore manages conversation, participant, and addressee persistence.
type ConversationStore interface {
	// CreateConversation creates a new conversation.
	// Returns ErrAlreadyExists if a conversation with the same ID exists.
	CreateConversation(ctx context.Context, conv *Conversation) error

	// GetConversation retrieves a conversation by ID.
	// Returns ErrNotFound if the conversation doesn't exist.
	GetConversation(ctx context.Context, id string) (*Conversation, error)

	// UpdateConversation updates an existing conversation's mutable metadata.
	// Returns ErrNotFound if the conversation doesn't exist.
	//
	// Lifecycle timestamps (ArchivedAt and DeletedAt) are ignored by
	// UpdateConversation: they are owned solely by dedicated lifecycle methods
	// (such as DeleteConversation) so a caller with a stale Conversation
	// snapshot cannot clear or resurrect a concurrent archive or delete.
	//
	// A conversation keeps the project it was created with. The row is
	// written only when the requested ProjectID equals the stored one; a nil
	// ProjectID clears the project of a direct conversation (direct
	// conversations carry no project) and otherwise matches only a row with
	// no project. Any other combination returns
	// ErrConversationProjectMismatch and writes nothing.
	UpdateConversation(ctx context.Context, conv *Conversation) error

	// DeleteConversation soft-deletes a conversation by setting DeletedAt.
	// Returns ErrNotFound if the conversation doesn't exist.
	DeleteConversation(ctx context.Context, id string) error

	// SetConversationArchived sets (when at != nil) or clears (when at == nil)
	// conversations.archived_at on a live (deleted_at IS NULL) conversation.
	// Archiving an already-archived conversation is idempotent and preserves
	// its existing ArchivedAt timestamp. If pred.InactiveBefore is non-nil,
	// the row must also have last_activity_at < *pred.InactiveBefore.
	// Returns ErrNotFound if no live conversation matches the predicates.
	SetConversationArchived(ctx context.Context, id string, at *time.Time, pred ArchivePredicate) (*Conversation, error)

	// ListConversations returns conversations matching the filter.
	ListConversations(ctx context.Context, filter ConversationFilter, opts ListOptions) (*ListResult[Conversation], error)

	// GetConversationByExternalRef looks up a conversation by (surface, external_ref).
	// Returns ErrNotFound if no matching active (non-deleted) conversation exists.
	// This is the read-only counterpart of UpsertConversationByExternalRef.
	GetConversationByExternalRef(ctx context.Context, surface, externalRef string) (*Conversation, error)

	// GetConversationsByExternalRefs is GetConversationByExternalRef for
	// many external refs on one surface in one lookup. Only active
	// (non-deleted) conversations are returned; refs with no match are
	// absent. The returned map is keyed by external ref.
	GetConversationsByExternalRefs(ctx context.Context, surface string, externalRefs []string) (map[string]*Conversation, error)

	// UpsertConversationByExternalRef creates or updates a conversation keyed on (surface, external_ref).
	// This is the idempotent broker-edge operation. Returns the conversation (created or existing).
	// The project is set only when the conversation is created. Updating an
	// existing conversation never writes its project: a different non-nil
	// ProjectID returns ErrConversationProjectMismatch with no write, and a
	// conversation created without a project stays without one.
	// CRITICAL: this must be safe under concurrent calls — the UNIQUE partial index is the guard.
	UpsertConversationByExternalRef(ctx context.Context, conv *Conversation) (*Conversation, error)

	// AddParticipant adds a principal to a conversation.
	// Returns ErrAlreadyExists if the participant already exists.
	AddParticipant(ctx context.Context, p *ConversationParticipant) error

	// EnsureParticipant ensures a participant row exists. If the participant
	// already exists (active or soft-removed), the row is left untouched.
	// Unlike AddParticipant, this does not clear left_at on existing rows.
	EnsureParticipant(ctx context.Context, p *ConversationParticipant) error

	// RemoveParticipant soft-removes a participant by setting LeftAt.
	// Returns ErrNotFound if the participant doesn't exist.
	RemoveParticipant(ctx context.Context, conversationID, principalKind, principalID string) error

	// ListParticipants returns active participants of a conversation (where left_at IS NULL).
	ListParticipants(ctx context.Context, conversationID string) ([]ConversationParticipant, error)

	// GetConversationsForPrincipal returns conversations a principal participates in (active, left_at IS NULL).
	GetConversationsForPrincipal(ctx context.Context, principalKind, principalID string) ([]Conversation, error)

	// GetConversationsForPrincipalFiltered returns conversations a principal
	// actively participates in (left_at IS NULL, conversation deleted_at IS NULL),
	// honouring filter.Archived ("exclude" default | "include" | "only") and any
	// other non-empty filter fields.
	GetConversationsForPrincipalFiltered(ctx context.Context, principalKind, principalID string, filter ConversationFilter) ([]Conversation, error)

	// AddAddressee adds an addressee record to a message.
	// Returns ErrAlreadyExists if the addressee already exists.
	AddAddressee(ctx context.Context, a *MessageAddressee) error

	// ListAddressees returns all addressees for a message.
	ListAddressees(ctx context.Context, messageID string) ([]MessageAddressee, error)

	// UpdateDeliveryState updates the delivery state of an addressee.
	// Returns ErrNotFound if the addressee doesn't exist.
	UpdateDeliveryState(ctx context.Context, id string, state string, failureReason *string) error
}

// ThreadGroupStore manages project-scoped chat thread groups
// (ptone/scion#4424). A thread group is a named folder of group
// conversations; a conversation is in at most one thread group.
//
// The store does not check that a member conversation exists, is a group
// conversation or is in the group's project; the hub validates that before
// it files a thread. Reads skip members whose conversation is missing or
// soft-deleted. Archived conversations keep their membership and are
// returned. The limits in MaxThreadGroupsPerProject and
// MaxThreadsPerThreadGroup are enforced by the hub API, not here.
type ThreadGroupStore interface {
	// CreateThreadGroup creates a thread group. ProjectID, Name and
	// CreatedByKind (user or agent) are required. The name is validated
	// with ValidateThreadGroupName and stored trimmed; NameKey is computed.
	// An empty ID is generated. ID, Name, NameKey, CreatedAt and UpdatedAt
	// are written back to g. Returns ErrAlreadyExists if the project already
	// has a group with the same ThreadGroupNameKey (or the ID is taken), and
	// ErrInvalidInput for an invalid field.
	CreateThreadGroup(ctx context.Context, g *ThreadGroup) error

	// GetThreadGroup returns a thread group with its members.
	// Returns ErrNotFound if it does not exist.
	GetThreadGroup(ctx context.Context, id string) (*ThreadGroup, error)

	// ListThreadGroups returns a project's thread groups with their members,
	// ordered by NameKey in byte order (the same on every dialect), each
	// group's members ordered by AddedAt. A project
	// with no groups returns an empty, non-nil slice.
	ListThreadGroups(ctx context.Context, projectID string) ([]ThreadGroup, error)

	// CountThreadGroups returns how many thread groups a project has,
	// without loading them or their members (the hub's per-project limit
	// check).
	CountThreadGroups(ctx context.Context, projectID string) (int, error)

	// GetThreadGroupIDForConversation returns the ID of the thread group a
	// conversation is filed in, or "" when it is in none (including a
	// malformed ID). It is a point lookup on the unique conversation index
	// and does not check that the conversation is live.
	GetThreadGroupIDForConversation(ctx context.Context, conversationID string) (string, error)

	// RenameThreadGroup renames a thread group and bumps UpdatedAt (last
	// writer wins). Returns ErrNotFound if it does not exist,
	// ErrAlreadyExists if another group in the project has the same name
	// key, and ErrInvalidInput for an invalid name.
	RenameThreadGroup(ctx context.Context, id, name string) error

	// DeleteThreadGroup deletes a thread group and its member rows in one
	// transaction. The member conversations are not touched.
	// Returns ErrNotFound if it does not exist.
	DeleteThreadGroup(ctx context.Context, id string) error

	// SetThreadGroupMember files a conversation into a thread group. It is
	// an upsert on the conversation: a conversation in another group is
	// moved, atomically, and one already in this group is left unchanged.
	// The group's existence is checked in the same transaction; a missing
	// group returns ErrNotFound and writes nothing.
	SetThreadGroupMember(ctx context.Context, groupID, conversationID, addedBy string) error

	// AddThreadGroupMemberIfUnfiled files a conversation into a thread group
	// only if it is not in any thread group yet; a conversation that is
	// already filed (in this or another group) is left where it is. It
	// reports whether this call filed it. It relies on the unique
	// conversation index, so concurrent callers file a conversation once.
	// The group's existence is checked in the same transaction; a missing
	// group returns ErrNotFound and writes nothing. The automatic migration
	// of personal groups uses it (design section 5a, rule 3).
	AddThreadGroupMemberIfUnfiled(ctx context.Context, groupID, conversationID, addedBy string) (bool, error)

	// RemoveThreadGroupMember takes a conversation out of a thread group. It
	// is idempotent: a conversation that is not in that group, or a group ID
	// that matches no group (including a malformed one), is not an error.
	RemoveThreadGroupMember(ctx context.Context, groupID, conversationID string) error

	// RemoveThreadGroupMembersForConversation removes a conversation from
	// whatever thread group it is in. It is idempotent.
	RemoveThreadGroupMembersForConversation(ctx context.Context, conversationID string) error

	// DeleteThreadGroupsForProject deletes every thread group of a project
	// and their member rows in one transaction. It is idempotent.
	DeleteThreadGroupsForProject(ctx context.Context, projectID string) error
}

// =============================================================================
// Role Definitions and Bindings (Permissions Foundation Phase 1E)
// =============================================================================

// RoleStore defines role definition and role binding persistence operations.
type RoleStore interface {
	// GetRoleDefinition retrieves a role definition by ID.
	// Returns ErrNotFound if the role definition doesn't exist.
	GetRoleDefinition(ctx context.Context, id string) (*RoleDefinition, error)

	// GetRoleDefinitionsByIDs retrieves role definitions by a list of IDs.
	// Missing IDs are silently omitted from the result map.
	GetRoleDefinitionsByIDs(ctx context.Context, ids []string) (map[string]*RoleDefinition, error)

	// GetRoleDefinitionByName retrieves a role definition by name and scope type.
	// Returns ErrNotFound if the role definition doesn't exist.
	GetRoleDefinitionByName(ctx context.Context, name string, scopeType string) (*RoleDefinition, error)

	// ListRoleDefinitions returns all role definitions.
	ListRoleDefinitions(ctx context.Context) ([]*RoleDefinition, error)

	// CreateRoleDefinition creates a new role definition.
	// Returns ErrAlreadyExists if a role definition with the same name+scopeType exists.
	CreateRoleDefinition(ctx context.Context, rd *RoleDefinition) (*RoleDefinition, error)

	// GetRoleBinding retrieves a role binding by ID.
	// Returns ErrNotFound if the role binding doesn't exist.
	GetRoleBinding(ctx context.Context, id string) (*RoleBinding, error)

	// ListRoleBindingsForPrincipal returns all role bindings for a given principal.
	ListRoleBindingsForPrincipal(ctx context.Context, principalType, principalID string) ([]*RoleBinding, error)

	// ListRoleBindingsForPrincipals returns all role bindings matching any of the
	// given principals, optionally filtered by scope types and scope IDs.
	// This is the authorization hot-path query: it resolves bindings for the
	// entire principal closure (direct user + all transitive groups) and applicable
	// scopes (system + project) in ONE query.
	//
	// If scopeTypes is non-empty, only bindings with a matching scope_type are returned.
	// If scopeIDs is non-empty, only bindings with a matching scope_id are returned.
	// When scopeIDs is provided, system-scoped bindings (scope_type="system") are
	// always included regardless of the scope_id values — callers do not need to
	// pass "" to match system bindings.
	// Both filters are optional; passing nil/empty returns all scopes.
	ListRoleBindingsForPrincipals(ctx context.Context, principals []PrincipalRef, scopeTypes []string, scopeIDs []string) ([]*RoleBinding, error)

	// ListRoleBindingsForScope returns all role bindings for a given scope.
	ListRoleBindingsForScope(ctx context.Context, scopeType, scopeID string) ([]*RoleBinding, error)

	// CreateRoleBinding creates a new role binding.
	// Returns ErrAlreadyExists if the exact binding already exists.
	//
	// Validation enforced:
	//   - RoleDefinitionID must reference a valid role definition
	//   - Scope type must match the role definition's scope type
	//   - PrincipalType must be one of user/agent/group
	//   - super-admin and project-owner bindings are direct-user-only
	//   - Duplicate (role, principal, scope) is rejected
	//   - A federated account (UserKindFederated) is refused
	//     (ErrFederatedAccountRefused)
	//   - A role that does not confer membership (project-visitor) is
	//     refused (ErrNonMembershipRoleRefused); see CreateVisitorRoleBinding
	CreateRoleBinding(ctx context.Context, rb *RoleBinding) (*RoleBinding, error)

	// CreateVisitorRoleBinding creates a visitor grant: a binding of the
	// seeded project-visitor role (system, ConfersMembership false), at
	// project scope (non-empty ScopeID), to a user principal whose account
	// is UserKindFederated. Anything else is refused with
	// ErrVisitorBindingRefused (a missing user is ErrNotFound). NotBefore
	// and ExpiresAt are optional and stored as given. RoleDefinitionID may
	// be empty, in which case the project-visitor role is resolved by
	// name. SourceRuleID, when set, names the project visitor rule that
	// creates the binding: the rule must exist, be of the binding's
	// project and of the account's home issuer, and be active now
	// (ErrVisitorBindingRefused otherwise); the binding then takes the
	// rule's window, read in the same transaction, in place of NotBefore
	// and ExpiresAt. Create a rule binding inside WithTx, so the rule
	// cannot change before the binding commits. Returns ErrAlreadyExists for a duplicate. It is safe to
	// call on the store passed to WithTx.
	CreateVisitorRoleBinding(ctx context.Context, rb *RoleBinding) (*RoleBinding, error)

	// ListVisitorRoleBindings returns the project-visitor bindings at the
	// scope of projectID (the bindings CreateVisitorRoleBinding wrote),
	// oldest first. Bindings of any other role are not returned.
	ListVisitorRoleBindings(ctx context.Context, projectID string) ([]*RoleBinding, error)

	// UpdateVisitorRoleBindingWindow replaces the NotBefore and ExpiresAt
	// of the project-visitor binding id (nil clears a bound) and returns
	// the updated binding. A binding of any other role returns
	// ErrVisitorBindingRefused; a missing binding returns ErrNotFound. It
	// is safe to call on the store passed to WithTx.
	UpdateVisitorRoleBindingWindow(ctx context.Context, id string, notBefore, expiresAt *time.Time) (*RoleBinding, error)

	// DeleteRoleBinding deletes a role binding by ID.
	// Returns ErrNotFound if the role binding doesn't exist.
	DeleteRoleBinding(ctx context.Context, id string) error

	// DeleteRoleBindingsForPrincipal deletes all role bindings where the given
	// principal (type + ID) is the bound principal. Used for cascade delete
	// when a group is deleted — no orphan bindings may remain.
	DeleteRoleBindingsForPrincipal(ctx context.Context, principalType, principalID string) (int, error)

	// DeleteRoleBindingsForScope deletes all role bindings scoped to the given
	// scope type and ID. Used for cascade delete when a project is deleted.
	DeleteRoleBindingsForScope(ctx context.Context, scopeType, scopeID string) (int, error)

	// UpdateRoleDefinition updates an existing role definition.
	// Returns ErrNotFound if the role definition doesn't exist.
	UpdateRoleDefinition(ctx context.Context, rd *RoleDefinition) (*RoleDefinition, error)

	// UpdateSystemRoleDefinitionPermissions updates only the permissions list of
	// a system role definition. Unlike UpdateRoleDefinition, this method allows
	// modifying system roles and is intended for startup backfill operations.
	// Returns ErrNotFound if the role definition doesn't exist.
	UpdateSystemRoleDefinitionPermissions(ctx context.Context, id string, permissions []string) error

	// DeleteRoleDefinition deletes a role definition by ID.
	// Returns ErrNotFound if the role definition doesn't exist.
	DeleteRoleDefinition(ctx context.Context, id string) error

	// LockRoleDefinitionForAdminGuard acquires a serialization lock on the
	// given role definition row. On PostgreSQL this executes SELECT ... FOR
	// UPDATE, serializing concurrent transactions that both try to check the
	// last-admin count before mutating super-admin bindings. On SQLite this
	// is a plain existence check (SQLite already serializes all writes at the
	// database level).
	//
	// Must be called inside a transaction (WithTx) before checkLastSuperAdminTx
	// to prevent the READ COMMITTED race where two concurrent demotions/deletes
	// both observe the other admin and both commit, leaving zero super-admins.
	// Returns ErrNotFound if the role definition doesn't exist.
	LockRoleDefinitionForAdminGuard(ctx context.Context, roleDefinitionID string) error

	// ListAllRoleBindings returns all role bindings (admin view).
	// opts controls pagination and sort order. See RoleBindingListOptions for defaults.
	ListAllRoleBindings(ctx context.Context, opts RoleBindingListOptions) ([]*RoleBinding, error)

	// CountAllRoleBindings returns the total number of role bindings.
	CountAllRoleBindings(ctx context.Context) (int, error)

	// GetProjectMembership returns the project membership for a user in a project.
	// Returns ErrNotFound if the user is not a member of the project.
	// The project membership reads (this and ListProjectMembers) count only
	// active bindings of roles that confer membership
	// (RoleDefinition.ConfersProjectMembership): a visitor is not a member.
	GetProjectMembership(ctx context.Context, projectID, userID string) (*ProjectMembership, error)

	// ListProjectMembers returns all members of a project via role bindings.
	ListProjectMembers(ctx context.Context, projectID string) ([]*ProjectMembership, error)
}

// =============================================================================
// Delegation Edge Store (Permissions Foundation Phase 1G)
// =============================================================================

// AgentServiceAccountAssignmentStore persists the provenance of agent
// service-account assignments. Every method runs in the caller's
// transaction when called on a transaction-bound store.
type AgentServiceAccountAssignmentStore interface {
	// ReplaceAgentServiceAccountAssignment deactivates any active row for
	// a.AgentID (cause sa_replaced, a fresh operation ID) and inserts a as
	// the agent's active row. A conflicting active row surfaces as
	// ErrAlreadyExists.
	ReplaceAgentServiceAccountAssignment(ctx context.Context, a *AgentServiceAccountAssignment) error

	// ReplaceAgentServiceAccountAssignmentWith is
	// ReplaceAgentServiceAccountAssignment with the deactivation record of
	// the replaced row given by d. d.Cause must satisfy
	// ValidAssignmentDeactivationCause and d.OpID must be set.
	ReplaceAgentServiceAccountAssignmentWith(ctx context.Context, a *AgentServiceAccountAssignment, d Deactivation) error

	// GetActiveAgentServiceAccountAssignments returns the agent's active
	// rows, oldest first. More than one row is a defect that readers treat
	// as ambiguous.
	GetActiveAgentServiceAccountAssignments(ctx context.Context, agentID string) ([]AgentServiceAccountAssignment, error)

	// DeactivateAgentServiceAccountAssignments deactivates every active row
	// of the agent and records d. d.Cause must satisfy
	// ValidAssignmentDeactivationCause and d.OpID must be set.
	DeactivateAgentServiceAccountAssignments(ctx context.Context, agentID string, d Deactivation) (int, error)

	// DeactivateAgentServiceAccountAssignment deactivates the agent's row
	// rowID when it is active and records d. It returns 0 when that row is
	// not the agent's or is inactive. d.Cause must satisfy
	// ValidAssignmentDeactivationCause and d.OpID must be set.
	DeactivateAgentServiceAccountAssignment(ctx context.Context, agentID, rowID string, d Deactivation) (int, error)

	// ReactivateAgentServiceAccountAssignments reactivates exactly the
	// agent's rows deactivated with cause under opID and clears their
	// deactivation record. A conflict with an active row surfaces as
	// ErrAlreadyExists.
	ReactivateAgentServiceAccountAssignments(ctx context.Context, agentID string, cause EdgeDeactivationCause, opID string) (int, error)

	// RemarkDeactivatedAgentServiceAccountAssignments replaces the
	// deactivation record of the agent's inactive rows deactivated with
	// cause under opID (only the row with ID rowID when rowID is set) by
	// to. The rows stay inactive. to.Cause must satisfy
	// ValidAssignmentDeactivationCause and to.OpID must be set.
	RemarkDeactivatedAgentServiceAccountAssignments(ctx context.Context, agentID, rowID string, cause EdgeDeactivationCause, opID string, to Deactivation) (int, error)

	// PurgeInactiveAgentServiceAccountAssignments deletes up to batchSize
	// inactive rows older than cutoff (by deactivated_at, falling back to
	// updated when deactivated_at IS NULL), excluding rows needed to restore
	// a soft-deleted agent or an in-flight reincarnation. Returns
	// ErrInvalidInput if batchSize <= 0.
	PurgeInactiveAgentServiceAccountAssignments(ctx context.Context, cutoff time.Time, batchSize int) (int64, error)
}

// DelegationEdgeStore defines delegation edge persistence operations.
// Delegation edges record every authority-delegating relationship and are
// used by the live delegation ceiling to verify ancestor authority at
// decision time.
type DelegationEdgeStore interface {
	// CreateDelegationEdge records a new delegation edge.
	CreateDelegationEdge(ctx context.Context, edge *DelegationEdge) error

	// GetDelegationEdgesForDelegate returns active delegation edges where
	// the given principal is the delegate (receiving authority).
	GetDelegationEdgesForDelegate(ctx context.Context, delegateType, delegateID string) ([]*DelegationEdge, error)

	// GetDelegationEdgesForDelegator returns active delegation edges where
	// the given principal is the delegator (granting authority).
	GetDelegationEdgesForDelegator(ctx context.Context, delegatorType, delegatorID string) ([]*DelegationEdge, error)

	// DeactivateDelegationEdgesForDelegate deactivates every active edge
	// whose delegate is (delegateType, delegateID) and records d on each.
	// d.Cause and d.OpID are required; a zero d.At is set to the current
	// time. Returns the number of edges deactivated.
	DeactivateDelegationEdgesForDelegate(ctx context.Context, delegateType, delegateID string, d Deactivation) (int, error)

	// DeactivateDelegationEdge deactivates the delegate's edge edgeID when
	// it is active and records d. Returns 0 when the edge does not exist,
	// belongs to another delegate, or is already inactive.
	DeactivateDelegationEdge(ctx context.Context, delegateType, delegateID, edgeID string, d Deactivation) (int, error)

	// DeactivateDelegationEdgesForDelegator deactivates every active edge
	// whose delegator is (delegatorType, delegatorID) and records d on each,
	// with the same rules as DeactivateDelegationEdgesForDelegate.
	DeactivateDelegationEdgesForDelegator(ctx context.Context, delegatorType, delegatorID string, d Deactivation) (int, error)

	// ReactivateDelegationEdgesForDelegate reactivates exactly the inactive
	// edges of the delegate whose recorded deactivation cause equals cause
	// and whose operation ID equals opID, and clears their deactivation
	// record. A reactivation that would give the delegate a second active
	// edge in the same scope returns ErrAlreadyExists. Returns the number of
	// edges reactivated.
	ReactivateDelegationEdgesForDelegate(ctx context.Context, delegateType, delegateID string, cause EdgeDeactivationCause, opID string) (int, error)

	// RemarkDeactivatedDelegationEdgesForDelegate replaces the deactivation
	// record of the delegate's inactive edges deactivated with cause under
	// opID (only the edge with ID edgeID when edgeID is set) by to. Active
	// edges are never selected. Returns the number of edges updated.
	RemarkDeactivatedDelegationEdgesForDelegate(ctx context.Context, delegateType, delegateID, edgeID string, cause EdgeDeactivationCause, opID string, to Deactivation) (int, error)

	// GetDeactivatedDelegationEdgesForDelegate returns exactly the inactive
	// edges of the delegate whose recorded deactivation cause equals cause
	// and whose operation ID equals opID: the edges
	// ReactivateDelegationEdgesForDelegate with the same arguments would
	// reactivate. It writes nothing.
	GetDeactivatedDelegationEdgesForDelegate(ctx context.Context, delegateType, delegateID string, cause EdgeDeactivationCause, opID string) ([]*DelegationEdge, error)

	// GetDelegationEdge returns one edge by ID, active or not.
	// Returns ErrNotFound if the edge doesn't exist.
	GetDelegationEdge(ctx context.Context, edgeID string) (*DelegationEdge, error)

	// ListAllDelegationEdgesForDelegate returns every edge, active or not,
	// where the given principal is the delegate, oldest first.
	ListAllDelegationEdgesForDelegate(ctx context.Context, delegateType, delegateID string) ([]*DelegationEdge, error)

	// DeactivateDelegationEdgeGuarded deactivates edgeID with cause and
	// opID only when it is active and satisfies guard. guard.UpdatedAt is
	// compared as an instant, and the write's WHERE holds the exact stored
	// value just read, so a concurrent change refuses rather than being
	// overwritten. It reports false, with no write, when the precondition
	// does not hold; ErrNotFound when the edge does not exist.
	DeactivateDelegationEdgeGuarded(ctx context.Context, edgeID string, guard DelegationEdgeDeactivateGuard, cause EdgeDeactivationCause, opID string) (bool, error)

	// ReactivateDelegationEdge reactivates edgeID and clears its
	// deactivation record. It requires the edge to be inactive with
	// deactivation cause expectCause, and no other active edge for the
	// same delegate and scope; otherwise it returns ErrRevisionConflict
	// with no write. ErrNotFound when the edge does not exist.
	ReactivateDelegationEdge(ctx context.Context, edgeID string, expectCause EdgeDeactivationCause) error

	// ListDelegationDescendants returns the agents reachable from the root
	// principal (q.RootType, q.RootID) inside q.ProjectID, breadth-first.
	// It follows delegation edges with delegate type agent and scope
	// (project, q.ProjectID) that are active, or inactive with cause
	// EdgeDeactivationAgentSoftDelete or EdgeDeactivationAgentHardDelete.
	// With q.LegacyLinks it also follows, within the project, owner_id,
	// created_by (when owner_id is empty) and, from the root, ancestry
	// (when owner_id is empty). Every reached agent is expanded exactly
	// once, so cycles terminate and the walk continues below deleted
	// agents.
	//
	// Only reached agents whose agent row exists in q.ProjectID are
	// returned and counted, and, unless q.IncludeSoftDeleted, only those
	// that are not soft-deleted. With q.SkipHeldForRoot, agents that
	// already have an active hold for q.RootID are expanded but not
	// returned or counted. Every returned ref can therefore be held.
	// q.SkipHeldForRoot requires a user root (hold roots are users); with
	// an agent root the query returns ErrInvalidInput.
	//
	// q.RootID and q.ProjectID must be UUIDs (ErrInvalidInput otherwise);
	// IDs are compared and returned in canonical form, so a braced or
	// upper-case RootID gives the same result as its canonical form.
	//
	// The walk never truncates silently: when MaxDepth or MaxNodes is
	// reached with unvisited descendants remaining, it returns the
	// descendants found so far together with ErrDescendantLimit. A non-nil
	// error of any kind means the returned set is incomplete: callers must
	// refuse to act on it as the full set of descendants.
	//
	// The default depth bound (DefaultDescendantMaxDepth, 32) is deliberately
	// deeper than the delegation ceiling's chain bound: the ceiling refuses
	// authority through chains longer than its bound, but agents at such
	// depths still exist and can still run, so a walk that must reach every
	// agent rooted at a principal has to see past the ceiling's bound.
	//
	// Read-only; writes nothing.
	ListDelegationDescendants(ctx context.Context, q DescendantQuery) (DescendantResult, error)

	// PurgeInactiveDelegationEdges deletes up to batchSize inactive terminal
	// leaf agent delegation edges older than cutoff (by deactivated_at,
	// falling back to updated when deactivated_at IS NULL). Only edges whose
	// delegate_type is 'agent', whose delegate_id no longer exists in agents,
	// that have no outgoing edges in delegation_edges (preserving transitive
	// bridges for ListDelegationDescendants), and that are not referenced by
	// delegation_adoptions are eligible. Returns ErrInvalidInput if
	// batchSize <= 0.
	PurgeInactiveDelegationEdges(ctx context.Context, cutoff time.Time, batchSize int) (int64, error)
}

// DelegationAdoptionStore persists delegation-provenance adoption records.
type DelegationAdoptionStore interface {
	// CreateDelegationAdoption inserts a record. ID is generated when empty.
	CreateDelegationAdoption(ctx context.Context, rec *DelegationAdoption) error

	// UpdateDelegationAdoption writes the mutable fields of rec (status,
	// reason, edge IDs, after summary, actor) by ID.
	UpdateDelegationAdoption(ctx context.Context, rec *DelegationAdoption) error

	// GetDelegationAdoption returns a record by ID, or ErrNotFound.
	GetDelegationAdoption(ctx context.Context, id string) (*DelegationAdoption, error)

	// ListDelegationAdoptions returns matching records ordered by depth,
	// then creation, and the total match count.
	ListDelegationAdoptions(ctx context.Context, filter DelegationAdoptionFilter) ([]*DelegationAdoption, int, error)
}

// =============================================================================
// Agent Hold Store
// =============================================================================

// AgentHoldStore defines agent hold persistence operations. Holds are kept in
// their own table, so agent row writes never change them; hard-deleting an
// agent removes its holds.
type AgentHoldStore interface {
	// CreateAgentHolds inserts holds, skipping any whose (AgentID,
	// RootPrincipalID) already has an active hold, and returns the number
	// of rows this call inserted. Repeating the call, or racing it from
	// another hub instance, inserts nothing more while the holds are
	// active. ClearedAt and the cleared-by fields must be empty.
	// RootPrincipalType must be AgentHoldRootUser and RootPrincipalID a
	// UUID, stored in canonical form. Each hold's agent must have a row
	// whose project is the hold's ProjectID. Returns
	// ErrInvalidInput, and inserts nothing, for an unknown cause or
	// trigger, an invalid root principal, a malformed agent or project ID,
	// an agent with no row, or a ProjectID that is not the agent's project.
	//
	// ID and CreatedAt are set by the store on every call: every hold it
	// is given gets a fresh ID and the call's creation time, replacing any
	// value already set, so the same holds can be passed again. Both are
	// written to the holds only when the call returns without error, so a
	// call that returns an error leaves its holds unchanged. A written ID
	// names a stored row only for holds this call inserted; holds skipped
	// as already active have no row with that ID.
	//
	// Holds are inserted in ascending agent ID order (byte order of the
	// UUID), the order LockAgentRows locks agent rows in.
	//
	// Outside a transaction the call runs in its own and inserts all of its
	// rows or none. Inside WithTx it runs in the ambient transaction; the
	// caller must return the error (rolling the transaction back) for the
	// call to leave no rows. On any error it returns 0.
	CreateAgentHolds(ctx context.Context, holds []*AgentHold) (inserted int, err error)

	// HasActiveAgentHold reports whether the agent has at least one active
	// hold.
	HasActiveAgentHold(ctx context.Context, agentID string) (bool, error)

	// ListActiveAgentHolds returns the agent's active holds, oldest first.
	ListActiveAgentHolds(ctx context.Context, agentID string) ([]*AgentHold, error)

	// ListActiveAgentHoldsByProject returns the active holds of agents in
	// the project, ordered by ID, paginated with opts.Limit and
	// opts.Cursor (NextCursor is set when more rows exist). TotalCount is
	// not computed.
	ListActiveAgentHoldsByProject(ctx context.Context, projectID string, opts ListOptions) (*ListResult[AgentHold], error)

	// ClearAgentHolds clears every active hold of the agent, recording by
	// and reason, and returns the number cleared. by.Kind must be
	// ClearActorUser and by.ID a UUID; any other actor returns
	// ErrInvalidActor and clears nothing. reason is stored cut to at most
	// 2000 bytes.
	ClearAgentHolds(ctx context.Context, agentID string, by ClearActor, reason string) (int, error)
}

// =============================================================================
// Membership Loss Check Store
// =============================================================================

// MembershipLossCheckStore defines persistence for membership loss checks:
// durable work items, enqueued in the same transaction as the membership
// change, claimed with a lease and deleted on completion.
type MembershipLossCheckStore interface {
	// EnqueueMembershipLossCheck inserts check. Empty ID and zero
	// CreatedAt are filled in, and UserID and a non-empty ProjectID must be
	// UUIDs and are stored in canonical form. ID, CreatedAt, UserID and
	// ProjectID are written back to check only when the call returns without
	// error, so a call that returns an error leaves check unchanged.
	// Returns ErrInvalidInput for a missing or invalid user, an invalid
	// project or an unknown trigger.
	EnqueueMembershipLossCheck(ctx context.Context, check *MembershipLossCheck) error

	// ClaimMembershipLossChecks claims up to limit claimable checks
	// (LeaseUntil empty or past), oldest first: each claimed row gets
	// LeaseUntil = now + lease and Attempts incremented, and the claimed
	// rows are returned. On PostgreSQL the selection uses FOR UPDATE SKIP
	// LOCKED, so concurrent claimers receive disjoint rows without
	// waiting on each other. The returned Attempts value is the claim
	// token that CompleteMembershipLossCheck and FailMembershipLossCheck
	// take.
	ClaimMembershipLossChecks(ctx context.Context, limit int, lease time.Duration) ([]*MembershipLossCheck, error)

	// CompleteMembershipLossCheck deletes the check if it is still held by
	// the claim identified by claim (the claimed row's Attempts). If the
	// check was claimed again since, or no longer exists, it returns
	// ErrClaimLost and changes nothing.
	CompleteMembershipLossCheck(ctx context.Context, id string, claim int) error

	// FailMembershipLossCheck records errText as the check's last error if
	// the check is still held by the claim identified by claim. The lease
	// is kept, so the check becomes claimable again when it expires. If
	// the check was claimed again since, or no longer exists, it returns
	// ErrClaimLost and changes nothing.
	FailMembershipLossCheck(ctx context.Context, id string, claim int, errText string) error
}

// =============================================================================
// Agent Credential Store (Permissions Foundation Phase 1H)
// =============================================================================

// AgentCredentialStore defines agent credential persistence operations.
type AgentCredentialStore interface {
	// CreateAgentCredential records a newly issued agent token.
	CreateAgentCredential(ctx context.Context, cred *AgentCredential) error

	// GetAgentCredentialByJTIHash looks up a credential by its JTI hash.
	// Returns ErrNotFound if no credential exists with that hash.
	GetAgentCredentialByJTIHash(ctx context.Context, jtiHash string) (*AgentCredential, error)

	// GetAgentCredentialByID returns the credential with id, or ErrNotFound.
	// Agent delegation reads the exchange agent credential of a delegated
	// credential through it.
	GetAgentCredentialByID(ctx context.Context, id string) (*AgentCredential, error)

	// RevokeAgentCredential marks a credential as revoked.
	// Returns ErrNotFound if the credential doesn't exist.
	RevokeAgentCredential(ctx context.Context, id string, revokedBy string, reason string) error

	// RevokeAgentCredentialsByAgent revokes all active credentials for an agent.
	// Returns the number of credentials revoked.
	RevokeAgentCredentialsByAgent(ctx context.Context, agentID string, revokedBy string, reason string) (int, error)

	// UpdateAgentCredentialLastSeen updates the last_seen_at timestamp.
	UpdateAgentCredentialLastSeen(ctx context.Context, id string, lastSeen time.Time) error

	// PurgeExpiredAgentCredentials removes up to limit expired credentials
	// whose expires_at is strictly before cutoff. A non-positive limit uses
	// a safe default batch size.
	// Returns the number of credentials purged.
	PurgeExpiredAgentCredentials(ctx context.Context, cutoff time.Time, limit int) (int, error)

	// HasAgentCredentialForRun reports whether a credential row records a
	// token the hub issued to agentID for runID (revoked or not). An empty
	// runID always reports false.
	HasAgentCredentialForRun(ctx context.Context, agentID, runID string) (bool, error)

	// DeleteAgentCredentialsByProject permanently removes all agent credentials for a project.
	// Returns the number of credentials deleted.
	DeleteAgentCredentialsByProject(ctx context.Context, projectID string) (int, error)
}

// =============================================================================
// Agent Delegation Store (.design/agent-delegation.md §18.2)
// =============================================================================

// AgentDelegationStore persists agent delegation grants and the delegated
// credentials exchanged from them.
type AgentDelegationStore interface {
	// CreateAgentDelegationGrant inserts grant and sets grant.ID when it is
	// empty. It validates the boundary (a project boundary names a project,
	// a hub boundary names none) and refuses a ceiling version below 1 or
	// an empty ceiling.
	CreateAgentDelegationGrant(ctx context.Context, grant *AgentDelegationGrant) error

	// GetAgentDelegationGrant returns the grant with id, or ErrNotFound.
	GetAgentDelegationGrant(ctx context.Context, id string) (*AgentDelegationGrant, error)

	// MarkAgentDelegationGrantExchanged sets the grant's last_exchanged_at.
	// Returns ErrNotFound if the grant does not exist.
	MarkAgentDelegationGrantExchanged(ctx context.Context, id string, at time.Time) error

	// RevokeAgentDelegationGrant revokes the grant with id and every
	// unrevoked credential exchanged from it, with reason, recording
	// revokedBy and auditID on the grant. A grant that is already revoked
	// is left unchanged and reports revoked=false. Returns ErrNotFound if
	// the grant does not exist.
	RevokeAgentDelegationGrant(ctx context.Context, id, revokedBy, reason, auditID string, at time.Time) (revoked bool, err error)

	// CreateAgentDelegatedCredential inserts cred and sets cred.ID when it
	// is empty.
	CreateAgentDelegatedCredential(ctx context.Context, cred *AgentDelegatedCredential) error

	// GetAgentDelegatedCredentialByKeyHash returns the credential whose
	// key hash is keyHash, or ErrNotFound.
	GetAgentDelegatedCredentialByKeyHash(ctx context.Context, keyHash string) (*AgentDelegatedCredential, error)

	// UpdateAgentDelegatedCredentialLastSeen sets the credential's
	// last_seen_at. Callers treat a failure as best effort.
	UpdateAgentDelegatedCredentialLastSeen(ctx context.Context, id string, at time.Time) error

	// ListAgentDelegationGrants returns the grants that match filter,
	// newest first. At least one of filter.AgentID and filter.IssuerUserID
	// must be set; an empty filter returns ErrInvalidInput.
	ListAgentDelegationGrants(ctx context.Context, filter AgentDelegationGrantFilter) ([]*AgentDelegationGrant, error)

	// CountActiveAgentDelegationGrants counts the grants that match filter
	// and are active at now: not revoked and expiring after now. The same
	// filter rule as ListAgentDelegationGrants applies.
	CountActiveAgentDelegationGrants(ctx context.Context, filter AgentDelegationGrantFilter, now time.Time) (int, error)

	// LockAgentDelegationIssuer serializes grant issuance for one issuer.
	// On PostgreSQL it runs SELECT ... FOR UPDATE on the user row; on
	// SQLite, which serializes writes, it is a plain existence check. It
	// must run inside WithTx, before the per-issuer grant count. Returns
	// ErrNotFound if the user does not exist.
	LockAgentDelegationIssuer(ctx context.Context, userID string) error

	// LockAgentDelegationGrant serializes credential issuance and
	// revocation for one grant, the same way, on the grant row, and
	// returns the grant as read under the lock. Returns ErrNotFound if
	// the grant does not exist.
	LockAgentDelegationGrant(ctx context.Context, id string) (*AgentDelegationGrant, error)

	// GetAgentDelegatedCredential returns the delegated credential with
	// id, or ErrNotFound.
	GetAgentDelegatedCredential(ctx context.Context, id string) (*AgentDelegatedCredential, error)

	// ListActiveAgentDelegatedCredentials returns the credentials of the
	// given grants that are active at now (not revoked and expiring after
	// now), oldest first.
	ListActiveAgentDelegatedCredentials(ctx context.Context, grantIDs []string, now time.Time) ([]*AgentDelegatedCredential, error)

	// RevokeAgentDelegatedCredential revokes the credential with id, with
	// reason. The update is conditional on revoked_at being NULL: a
	// credential that is already revoked is left unchanged and reports
	// revoked=false. Returns ErrNotFound if the credential does not exist.
	RevokeAgentDelegatedCredential(ctx context.Context, id, reason string, at time.Time) (revoked bool, err error)

	// PurgeAgentDelegatedCredentials deletes every delegated credential
	// whose expiry is before expiredBefore, revoked or not, and returns
	// the number deleted. Grants are never purged.
	PurgeAgentDelegatedCredentials(ctx context.Context, expiredBefore time.Time) (int, error)
}

// AgentDelegationGrantFilter selects agent delegation grants by bound
// agent, by issuer, or both.
type AgentDelegationGrantFilter struct {
	AgentID      string
	IssuerUserID string
	// ExceptIssuedRunID, when set, leaves out the grants whose IssuedRunID
	// equals it. Grants with an empty IssuedRunID are never left out.
	ExceptIssuedRunID string
}

// =============================================================================
// Agent Identity Key Store (per-project display-name / slug uniqueness)
// =============================================================================

// AgentIdentityKeyStore defines agent identity-key persistence operations.
// An agent's identity keys are the distinct set {slug, slugify(displayName)};
// the store enforces uniqueness of each key within a project as a database
// invariant (UNIQUE(project_id, key)), including against soft-deleted agents.
type AgentIdentityKeyStore interface {
	// ReplaceAgentIdentityKeys atomically replaces agentID's identity-key
	// rows in projectID with keys: rows for keys no longer present are
	// deleted, rows for new keys are inserted, and rows for keys already
	// present are left alone. Returns ErrIdentityKeyConflict if any key in
	// keys is already reserved by a different agent in the project.
	ReplaceAgentIdentityKeys(ctx context.Context, agentID, projectID string, keys []string) error

	// DeleteAgentIdentityKeys removes all of agentID's identity-key rows,
	// freeing its keys for reuse. Used on hard delete/purge.
	DeleteAgentIdentityKeys(ctx context.Context, agentID string) error

	// ListAgentIdentityKeys returns every identity-key row in projectID,
	// across all agents.
	ListAgentIdentityKeys(ctx context.Context, projectID string) ([]*AgentIdentityKey, error)
}

// =============================================================================
// Mutation Audit Store (Authorization Mutation Audit Phase 1I)
// =============================================================================

// MutationAuditStore defines persistence operations for authorization mutation audit records.
type MutationAuditStore interface {
	// CreateMutationAudit stores a new mutation audit record.
	CreateMutationAudit(ctx context.Context, record *MutationAuditRecord) error

	// ListMutationAudits returns mutation audit records matching the filter.
	// Returns (records, total count, error).
	ListMutationAudits(ctx context.Context, filter MutationAuditFilter) ([]*MutationAuditRecord, int, error)

	// DeleteMutationAuditsBefore removes mutation audit records older than the given time.
	// Returns the number of records deleted.
	DeleteMutationAuditsBefore(ctx context.Context, before time.Time) (int, error)
}

// =============================================================================
// Quota Store (Permissions Phase 2B — Limits/Quotas)
// =============================================================================

// QuotaStore defines limit and quota persistence operations (Permissions Phase 2B).
type QuotaStore interface {
	// Limit definitions
	// CreateLimitDefinition creates a new limit definition.
	// Returns ErrAlreadyExists if a definition with the same name exists.
	CreateLimitDefinition(ctx context.Context, def *LimitDefinition) (*LimitDefinition, error)

	// GetLimitDefinition retrieves a limit definition by ID.
	// Returns ErrNotFound if the definition doesn't exist.
	GetLimitDefinition(ctx context.Context, id string) (*LimitDefinition, error)

	// GetLimitDefinitionByName retrieves a limit definition by name.
	// Returns ErrNotFound if the definition doesn't exist.
	GetLimitDefinitionByName(ctx context.Context, name string) (*LimitDefinition, error)

	// ListLimitDefinitions returns all limit definitions.
	ListLimitDefinitions(ctx context.Context) ([]*LimitDefinition, error)

	// UpdateLimitDefinition updates an existing limit definition.
	// Returns ErrNotFound if the definition doesn't exist.
	UpdateLimitDefinition(ctx context.Context, def *LimitDefinition) (*LimitDefinition, error)

	// DeleteLimitDefinition deletes a limit definition by ID.
	// Returns ErrNotFound if the definition doesn't exist.
	DeleteLimitDefinition(ctx context.Context, id string) error

	// Entitlement bindings
	// CreateEntitlementBinding creates a new entitlement binding.
	// Returns ErrAlreadyExists if the exact binding already exists.
	CreateEntitlementBinding(ctx context.Context, binding *EntitlementBinding) (*EntitlementBinding, error)

	// GetEntitlementBinding retrieves an entitlement binding by ID.
	// Returns ErrNotFound if the binding doesn't exist.
	GetEntitlementBinding(ctx context.Context, id string) (*EntitlementBinding, error)

	// ListEntitlementBindings returns all entitlement bindings for a limit definition.
	ListEntitlementBindings(ctx context.Context, limitDefinitionID string) ([]*EntitlementBinding, error)

	// ListEntitlementBindingsForSubject returns all entitlement bindings for a given subject.
	ListEntitlementBindingsForSubject(ctx context.Context, subjectType, subjectID string) ([]*EntitlementBinding, error)

	// UpdateEntitlementBinding updates an existing entitlement binding.
	// Returns ErrNotFound if the binding doesn't exist.
	UpdateEntitlementBinding(ctx context.Context, binding *EntitlementBinding) (*EntitlementBinding, error)

	// UpdateEntitlementBindingIfMatch atomically updates an existing entitlement
	// binding only if its stored updated_at (at microsecond precision) matches
	// expectedUpdatedAt. Returns ErrRevisionConflict on mismatch or ErrNotFound
	// if the binding does not exist.
	UpdateEntitlementBindingIfMatch(ctx context.Context, binding *EntitlementBinding, expectedUpdatedAt time.Time) (*EntitlementBinding, error)

	// DeleteEntitlementBinding deletes an entitlement binding by ID.
	// Returns ErrNotFound if the binding doesn't exist.
	DeleteEntitlementBinding(ctx context.Context, id string) error

	// Usage reservations
	// CreateUsageReservation creates a new usage reservation. When the
	// resource already holds an active reservation for the same limit
	// definition, it returns ErrActiveReservationExists and writes nothing.
	CreateUsageReservation(ctx context.Context, reservation *UsageReservation) (*UsageReservation, error)

	// CountActiveReservations counts non-released reservations for a specific
	// limit, subject, and scope. Only reservations with released_at IS NULL are counted.
	CountActiveReservations(ctx context.Context, limitDefinitionID, subjectID, scopeType, scopeID string) (int64, error)

	// ReleaseReservation releases a reservation by setting released_at.
	// The record is retained for auditing. Matches on limit_definition_id and resource_id.
	ReleaseReservation(ctx context.Context, limitDefinitionID, resourceID string) error

	// ReleaseReservationByID releases one reservation by its ID, in a
	// single conditional write: only while that row is still active. It
	// returns ErrNotFound when the row is missing or already released, so a
	// caller acting on an earlier read never releases a newer reservation
	// of the same resource.
	ReleaseReservationByID(ctx context.Context, reservationID string) error

	// ReleaseReservationIfAgent releases agentID's active reservation for
	// the limit only if cond holds on the agent row, in one transaction: it
	// locks the agent row (SELECT ... FOR UPDATE on Postgres; writers are
	// serialized on SQLite), evaluates cond on it and releases in the same
	// transaction. released is false when cond does not hold or no active
	// row matches. A missing agent row returns ErrNotFound unless
	// cond.OnlyIfAgentAbsent is set (in which case a missing row satisfies
	// the condition and any existing row returns released=false, err=nil).
	// Must not be called from inside WithTx.
	ReleaseReservationIfAgent(ctx context.Context, limitDefinitionID, agentID string, cond AgentReleaseCond) (released bool, err error)

	// ReleaseReservationIfScopeBrokerAbsent releases the active reservation
	// reservationID only while no Runtime Broker row has the ID scopeID, in
	// one conditional write. An unparseable scopeID matches no broker, so
	// the row is released. A broker registered with that ID before the
	// write keeps the row. A missing or already released reservation
	// reports false with no error.
	ReleaseReservationIfScopeBrokerAbsent(ctx context.Context, reservationID, scopeID string) (released bool, err error)

	// ReleaseReservationsByResource releases all reservations for a given resource ID.
	ReleaseReservationsByResource(ctx context.Context, resourceID string) error

	// ListActiveReservations returns active (non-released) reservations for a limit and scope.
	ListActiveReservations(ctx context.Context, limitDefinitionID, scopeType, scopeID string) ([]*UsageReservation, error)

	// ListActiveReservationsByScopeType returns active (non-released)
	// reservations for a limit across every scope ID of scopeType, in one
	// query, ordered by created_at ascending (the same order
	// ListActiveReservations uses within a single scope). Callers that need
	// one scope's rows filter on UsageReservation.ScopeID (ptone/scion#2314).
	ListActiveReservationsByScopeType(ctx context.Context, limitDefinitionID, scopeType string) ([]*UsageReservation, error)

	// CountActiveReservationsByScope returns the number of active
	// (non-released) reservations for a limit and scopeType, grouped by scope
	// ID, in one query. Scope IDs with no active reservation are absent from
	// the map (ptone/scion#2314).
	CountActiveReservationsByScope(ctx context.Context, limitDefinitionID, scopeType string) (map[string]int64, error)

	// HasActiveReservation reports whether resourceID already holds a
	// non-released reservation for the given limit, regardless of scope.
	// Used to make re-reservation idempotent (ptone/scion#1963): a caller
	// re-reserving on agent start/resume must not create a second active
	// reservation for an agent that already holds one.
	HasActiveReservation(ctx context.Context, limitDefinitionID, resourceID string) (bool, error)

	// GetActiveReservation returns resourceID's non-released reservation
	// for the given limit, whatever its scope, or ErrNotFound when there is
	// none. At most one exists (the unique active (limit_definition_id,
	// resource_id) index). Released reservations are never returned.
	GetActiveReservation(ctx context.Context, limitDefinitionID, resourceID string) (*UsageReservation, error)

	// TransferBrokerReservation leaves req.AgentID with exactly one active
	// reservation for req.LimitDefinitionID, broker-scoped on req.ToBrokerID,
	// in one transaction:
	//  1. Locks the agent row (FOR UPDATE on Postgres; SQLite serializes
	//     writers). A missing or soft-deleted (DeletedAt set) agent row
	//     returns ErrNotFound.
	//  2. RequireAgentOnTo: checks RuntimeBrokerID (TransferAgentElsewhere).
	//     Cond: evaluates it (TransferStale).
	//  3. Reads the agent's active reservation for the limit, locked.
	//     FromReservationID set: the row must exist with that ID
	//     (TransferStale).
	//  4. Row is broker-scoped on ToBrokerID: TransferAlreadyOn.
	//  5. No row and !CreateIfAbsent: TransferAbsent.
	//  6. Cap > 0: counts active rows with the predicate Reserve uses
	//     (CountActiveReservations: subject = scope = (broker, ToBrokerID));
	//     count >= Cap returns ErrQuotaExceeded with TargetCount set to count.
	//  7. Releases the held row, if any (released_at = now WHERE id AND
	//     released_at IS NULL); affected rows != 1 rolls back with
	//     ErrTransferRaced. Never falls through to the insert.
	//  8. Inserts a new broker-scoped row on ToBrokerID (subject ToBrokerID,
	//     reserved 1, created_at now). A unique violation returns
	//     ErrActiveReservationExists.
	// Every error rolls the whole transaction back: the agent keeps the
	// reservation it had. CreateIfAbsent together with FromReservationID
	// returns ErrInvalidTransfer before any read. Must not be called from
	// inside WithTx.
	TransferBrokerReservation(ctx context.Context, req BrokerReservationTransfer) (BrokerReservationTransferResult, error)

	// PurgeReleasedUsageReservations deletes up to batchSize rows from
	// usage_reservations where released_at IS NOT NULL and
	// released_at < cutoff, oldest first. Active (unreleased) reservations
	// are never deleted. Returns ErrInvalidInput if batchSize <= 0.
	PurgeReleasedUsageReservations(ctx context.Context, cutoff time.Time, batchSize int) (int64, error)

	// AggregateActiveReservations counts the active (non-released)
	// reservations for a limit and scope, across every subject, and sums
	// their Reserved amounts, in one query. resourceIDPrefix, when not
	// empty, restricts the aggregate to reservations whose resource_id
	// starts with it (a workload class, see pkg/desktop/budget.ResourceKey).
	// Safe to call on the store passed to WithTx (ptone/scion#12807).
	AggregateActiveReservations(ctx context.Context, limitDefinitionID, scopeType, scopeID, resourceIDPrefix string) (ReservationAggregate, error)

	// LockBrokerBudget serializes shared-budget admission and release for
	// one Runtime Broker until the surrounding transaction ends
	// (ptone/scion#12807). Must be called inside WithTx, before the budget
	// reads (returns ErrInvalidInput outside WithTx). On PostgreSQL it
	// acquires the transaction-scoped two-key advisory lock
	// (LockBrokerBudget, StableProjectHash(brokerID)); on SQLite, which
	// serializes write transactions, it is a no-op once inside WithTx and
	// the caller's in-process broker mutex provides the exclusion.
	LockBrokerBudget(ctx context.Context, brokerID string) error
}

// BrokerReservationTransfer asks TransferBrokerReservation to leave AgentID
// with exactly one active reservation for LimitDefinitionID, on ToBrokerID.
type BrokerReservationTransfer struct {
	LimitDefinitionID string
	AgentID           string
	ToBrokerID        string
	// Cap > 0 counts the active broker-scoped reservations on ToBrokerID
	// inside the transaction and refuses with ErrQuotaExceeded, writing
	// nothing, when count >= Cap. Cap <= 0 is unchecked.
	Cap int64
	// CreateIfAbsent inserts the reservation on ToBrokerID when the agent
	// holds none. When false, an agent holding none reports TransferAbsent
	// and nothing is written.
	CreateIfAbsent bool
	// RequireAgentOnTo requires the locked agent row's RuntimeBrokerID to
	// equal ToBrokerID, else TransferAgentElsewhere and nothing is written.
	RequireAgentOnTo bool
	// FromReservationID, when set, requires the agent's held active row to
	// be exactly this ID (a caller acting on a row it read never moves a
	// newer one). A different row, or none, reports TransferStale and
	// nothing is written. CreateIfAbsent must be false when it is set:
	// both set returns ErrInvalidTransfer before any read.
	FromReservationID string
	// Cond, when non-nil, is evaluated on the locked agent row; if it does
	// not hold, TransferStale and nothing is written.
	Cond *TransferAgentCond
}

// TransferAgentCond holds preconditions on the agent row that
// TransferBrokerReservation has locked, for callers acting on an earlier
// read. Every set field must hold. It differs from AgentReleaseCond (the
// condition of ReleaseReservationIfAgent) on purpose: NoClaim excludes stop
// claims too, HoldsCapacity is the inverse of NotCounted, and NotInFlight
// has no release counterpart.
type TransferAgentCond struct {
	// CheckRunID: the row's RunID must equal ExpectedRunID (empty included).
	CheckRunID    bool
	ExpectedRunID string
	// NoClaim: StartClaimID must be "" (no claim of any kind, stop included).
	NoClaim bool
	// HoldsCapacity: AgentHoldsBrokerCapacity(row) must be true.
	HoldsCapacity bool
	// NotInFlight: !ReincarnationInFlight(row.ReincarnationState).
	NotInFlight bool
}

// Holds reports whether c holds for the agent row a.
func (c TransferAgentCond) Holds(a *Agent) bool {
	if c.CheckRunID && a.RunID != c.ExpectedRunID {
		return false
	}
	if c.NoClaim && a.StartClaimID != "" {
		return false
	}
	if c.HoldsCapacity && !AgentHoldsBrokerCapacity(a) {
		return false
	}
	if c.NotInFlight && ReincarnationInFlight(a.ReincarnationState) {
		return false
	}
	return true
}

// BrokerReservationTransferOutcome is what TransferBrokerReservation did.
type BrokerReservationTransferOutcome string

const (
	// TransferAlreadyOn: the active row was already on ToBrokerID; no write.
	TransferAlreadyOn BrokerReservationTransferOutcome = "already_on"
	// TransferMoved: the old row was released and a new row inserted.
	TransferMoved BrokerReservationTransferOutcome = "moved"
	// TransferCreated: none was held and CreateIfAbsent inserted one.
	TransferCreated BrokerReservationTransferOutcome = "created"
	// TransferAbsent: none was held, !CreateIfAbsent and no
	// FromReservationID; no write.
	TransferAbsent BrokerReservationTransferOutcome = "absent"
	// TransferAgentElsewhere: RequireAgentOnTo failed; no write.
	TransferAgentElsewhere BrokerReservationTransferOutcome = "agent_elsewhere"
	// TransferStale: FromReservationID or Cond failed; no write.
	TransferStale BrokerReservationTransferOutcome = "stale"
)

// BrokerReservationTransferResult is the result of
// TransferBrokerReservation.
type BrokerReservationTransferResult struct {
	Outcome BrokerReservationTransferOutcome
	// FromScopeType and FromScopeID are the scope of the released row
	// (TransferMoved).
	FromScopeType string
	FromScopeID   string
	// ReleasedID is the ID of the released row (TransferMoved).
	ReleasedID string
	// ReservationID is the active row on ToBrokerID afterwards (empty when
	// no row is on it).
	ReservationID string
	// TargetCount is the active broker-scoped reservation count observed on
	// ToBrokerID when Cap > 0 refuses the transfer with ErrQuotaExceeded.
	TargetCount int64
}

// =============================================================================
// Access Constraint Store (AC1 — Operator Access Constraint Backend)
// =============================================================================

// AccessConstraintStore defines persistence operations for access constraints.
type AccessConstraintStore interface {
	// CreateAccessConstraint creates a new access constraint.
	// Returns ErrAlreadyExists if a constraint with the same name and scope exists.
	// Sets revision=1 on insert.
	CreateAccessConstraint(ctx context.Context, c *AccessConstraint) (*AccessConstraint, error)

	// GetAccessConstraint retrieves an access constraint by ID.
	// Returns ErrNotFound if the constraint doesn't exist.
	GetAccessConstraint(ctx context.Context, id string) (*AccessConstraint, error)

	// UpdateAccessConstraint updates an existing access constraint.
	// Returns ErrNotFound if the constraint doesn't exist.
	// Increments revision atomically. If expectedRevision > 0, returns
	// ErrRevisionConflict if the stored revision differs (optimistic concurrency).
	UpdateAccessConstraint(ctx context.Context, c *AccessConstraint, expectedRevision int64) (*AccessConstraint, error)

	// DeleteAccessConstraint deletes an access constraint by ID, returning the
	// deleted constraint state as locked inside the transaction.
	// Returns ErrNotFound if the constraint doesn't exist.
	// If expectedRevision > 0, returns ErrRevisionConflict if the stored
	// revision differs (optimistic concurrency), leaving the constraint intact.
	DeleteAccessConstraint(ctx context.Context, id string, expectedRevision int64) (*AccessConstraint, error)

	// ListAccessConstraints returns all access constraints with pagination.
	// limit of 0 defaults to 100. Maximum allowed limit is 1000.
	// Kept for callers that page through all constraints (loadAllAccessConstraints).
	ListAccessConstraints(ctx context.Context, limit, offset int) ([]*AccessConstraint, error)

	// ListAccessConstraintsFiltered returns access constraints with SQL-level
	// filtering, sorting, and cursor-based pagination.
	// Returns: items, nextPageToken, totalCount, error.
	ListAccessConstraintsFiltered(ctx context.Context, opts AccessConstraintListOptions) ([]*AccessConstraint, string, int, error)

	// CountAccessConstraints returns the total number of access constraints.
	CountAccessConstraints(ctx context.Context) (int, error)

	// ResolveApplicableConstraints returns all constraints that may apply to
	// the given set of principals and scopes. The caller should further filter
	// by subject matching and time window evaluation.
	//
	// This is a batched lookup: it returns constraints where:
	// - subject_kind is "all_principals", OR
	// - subject_kind is "principal" and the principal matches one of the given principals, OR
	// - subject_kind is "group_closure" and the group matches one of the given principals.
	//
	// AND the scope matches one of the given scopes (system matches everything,
	// project matches the specific project).
	ResolveApplicableConstraints(ctx context.Context, principals []PrincipalRef, scopeTypes []string, scopeIDs []string) ([]*AccessConstraint, error)

	// ListConstraintsForScope returns all constraints scoped to the given scope.
	ListConstraintsForScope(ctx context.Context, scopeType, scopeID string) ([]*AccessConstraint, error)

	// DisableAccessConstraint disables a constraint (for offline recovery).
	// Returns ErrNotFound if the constraint doesn't exist.
	DisableAccessConstraint(ctx context.Context, id string) error

	// AppendConstraintHistoryTx appends one purpose-specific live-boundary
	// history row and atomically enforces the newest-1,000-row retention cap.
	// Callers must use the Store passed by WithTx so the row, retention, and
	// boundary mutation share a transaction.
	AppendConstraintHistoryTx(ctx context.Context, entry *AccessConstraintHistory) error

	// ListConstraintHistory returns retained rows newest-first. The milestone-1
	// writer tests use this method; API pagination is owned by #2405.
	ListConstraintHistory(ctx context.Context, constraintID string) ([]*AccessConstraintHistory, error)
}

// ErrUserMerged is returned by UserStore.CreateUser and UserStore.UpdateUser
// for a user whose status is UserStatusMerged, or for an update that would
// set that status.
var ErrUserMerged = errors.New("the user has been merged")

// ExternalIdentityBinding represents a persistent mapping from an external
// identity provider's (provider, issuer, subject) triple to a local Hub user.
// Used by the GE Google credential exchange and interactive multi-identity
// sign-in to persist stable cross-login identity linkage.
type ExternalIdentityBinding struct {
	ID            string     `json:"id"`
	Provider      string     `json:"provider"` // e.g. "google"
	Issuer        string     `json:"issuer"`   // canonical issuer URL
	Subject       string     `json:"subject"`  // stable provider subject
	UserID        string     `json:"userId"`   // FK to User.ID
	Email         string     `json:"email"`    // lowercase normalized email
	EmailVerified bool       `json:"emailVerified"`
	HostedDomain  string     `json:"hostedDomain,omitempty"`
	DisplayName   string     `json:"displayName,omitempty"`
	AvatarURL     string     `json:"avatarUrl,omitempty"`
	IsPrimary     bool       `json:"isPrimary"`
	LastLoginAt   *time.Time `json:"lastLoginAt,omitempty"`
	CreatedAt     time.Time  `json:"createdAt"`
	UpdatedAt     time.Time  `json:"updatedAt"`
}

// ExternalIdentityStore provides durable persistence for external identity
// bindings with transactional uniqueness on (provider, issuer, subject).
type ExternalIdentityStore interface {
	// GetExternalIdentity looks up a binding by (provider, issuer, subject).
	// Returns ErrNotFound if no binding exists.
	GetExternalIdentity(ctx context.Context, provider, issuer, subject string) (*ExternalIdentityBinding, error)

	// GetExternalIdentityByID looks up a binding by its UUID.
	// Returns ErrNotFound if no binding exists.
	GetExternalIdentityByID(ctx context.Context, id string) (*ExternalIdentityBinding, error)

	// CreateExternalIdentity atomically creates a new binding.
	// Returns an error if a binding for this (provider, issuer, subject)
	// already exists (unique constraint violation).
	CreateExternalIdentity(ctx context.Context, binding *ExternalIdentityBinding) error

	// UpdateExternalIdentity updates mutable metadata fields on an existing
	// binding (email, email_verified, hosted_domain, display_name, avatar_url,
	// is_primary, last_login_at). Returns ErrNotFound if the binding does not exist.
	UpdateExternalIdentity(ctx context.Context, binding *ExternalIdentityBinding) error

	// UpdateExternalIdentityEmail updates the email field of an existing binding.
	UpdateExternalIdentityEmail(ctx context.Context, id, email string) error

	// UpdateExternalIdentityLoginMetadata updates login-observed metadata
	// (email_verified, hosted_domain, display_name, avatar_url, last_login_at)
	// without overwriting is_primary or email. Empty hostedDomain, displayName,
	// or avatarURL values leave the stored columns unchanged.
	UpdateExternalIdentityLoginMetadata(ctx context.Context, id string, emailVerified bool, hostedDomain, displayName, avatarURL string, lastLoginAt time.Time) error

	// SetExternalIdentityPrimary updates only the is_primary flag of an existing binding.
	SetExternalIdentityPrimary(ctx context.Context, id string, isPrimary bool) error

	// GetExternalIdentitiesByUserID returns all bindings for a given user.
	GetExternalIdentitiesByUserID(ctx context.Context, userID string) ([]*ExternalIdentityBinding, error)

	// GetExternalIdentitiesByEmail returns all bindings matching email (case-insensitive).
	GetExternalIdentitiesByEmail(ctx context.Context, email string) ([]*ExternalIdentityBinding, error)

	// DeleteExternalIdentity deletes a binding by its UUID.
	// Returns ErrNotFound if no binding exists.
	DeleteExternalIdentity(ctx context.Context, id string) error

	// BackfillPrimaryExternalIdentities idempotently marks one Google binding
	// as is_primary=true for every user that has at least one provider="google"
	// binding and no current primary binding (preferring the row matching
	// lower(email) == lower(users.email), else earliest created_at).
	// Returns the number of rows promoted.
	BackfillPrimaryExternalIdentities(ctx context.Context) (int, error)
}

// Identity link challenge purposes.
const (
	IdentityLinkPurposeLink        = "link"
	IdentityLinkPurposeMergeVerify = "merge_verify"
)

// IdentityLinkChallenge holds short-lived, single-use server-side state for
// interactive identity linking and self-service merge verification.
type IdentityLinkChallenge struct {
	ID                   string     `json:"id"`
	StateHash            string     `json:"-"`
	CSRFCookieHash       string     `json:"-"`
	UserID               string     `json:"userId"`
	InitiatingIdentityID string     `json:"initiatingIdentityId,omitempty"`
	SessionGeneration    int64      `json:"sessionGeneration"`
	Purpose              string     `json:"purpose"`
	Provider             string     `json:"provider"`
	Nonce                string     `json:"-"`
	PKCEVerifier         string     `json:"-"`
	RedirectAfter        string     `json:"redirectAfter,omitempty"`
	ExpiresAt            time.Time  `json:"expiresAt"`
	ConsumedAt           *time.Time `json:"consumedAt,omitempty"`
	VerifiedSourceUserID string     `json:"verifiedSourceUserId,omitempty"`
	VerifiedSourceSub    string     `json:"-"`
	TicketExpiresAt      *time.Time `json:"ticketExpiresAt,omitempty"`
	CommittedAt          *time.Time `json:"committedAt,omitempty"`
	CreatedAt            time.Time  `json:"createdAt"`
}

// IdentityLinkChallengeStore provides atomic single-use persistence for
// OAuth identity-link and merge-verification challenges.
type IdentityLinkChallengeStore interface {
	// CreateIdentityLinkChallenge persists a new single-use challenge.
	CreateIdentityLinkChallenge(ctx context.Context, challenge *IdentityLinkChallenge) error

	// ConsumeIdentityLinkChallenge atomically marks the matching unconsumed,
	// unexpired challenge as consumed (setting consumed_at = now and clearing
	// nonce and pkce_verifier in storage) and returns the pre-clear challenge
	// values. Returns ErrNotFound if no matching unconsumed, unexpired
	// challenge exists (including on concurrent replay).
	ConsumeIdentityLinkChallenge(ctx context.Context, stateHash, csrfCookieHash, userID, purpose string, now time.Time) (*IdentityLinkChallenge, error)

	// SetIdentityLinkChallengeTicket binds a verified source account and
	// ticket expiry onto an already-consumed merge_verify challenge.
	SetIdentityLinkChallengeTicket(ctx context.Context, id, userID, sourceUserID, sourceSub string, ticketExpiresAt time.Time) error

	// GetIdentityLinkChallengeTicket loads an uncommitted, unexpired
	// merge_verify ticket owned by userID.
	GetIdentityLinkChallengeTicket(ctx context.Context, id, userID string, now time.Time) (*IdentityLinkChallenge, error)

	// ConsumeIdentityLinkChallengeTicket atomically marks a merge_verify
	// ticket as committed (committed_at = now WHERE committed_at IS NULL AND
	// ticket_expires_at > now). Returns ErrNotFound on replay, expiry, or
	// ownership mismatch.
	ConsumeIdentityLinkChallengeTicket(ctx context.Context, id, userID string, now time.Time) (*IdentityLinkChallenge, error)

	// DeleteExpiredIdentityLinkChallenges removes expired challenges while
	// preserving active merge tickets whose ticket_expires_at >= cutoff.
	DeleteExpiredIdentityLinkChallenges(ctx context.Context, cutoff time.Time) (int, error)
}

// UserMerge mode, status, and conflict-resolution constants.
const (
	UserMergeModeAdmin       = "admin"
	UserMergeModeSelfService = "self_service"

	UserMergeStatusCompleted  = "completed"
	UserMergeStatusRolledBack = "rolled_back"

	UserMergeConflictKeepTarget   = "keep_target"
	UserMergeConflictRenameSource = "rename_source"
)

// UserMerge is the durable audit record and tombstone mapping for a completed
// duplicate-user merge (ptone/scion#12661).
type UserMerge struct {
	ID                    string     `json:"id"`
	SourceUserID          string     `json:"sourceUserId"`
	TargetUserID          string     `json:"targetUserId"`
	InitiatedByUserID     string     `json:"initiatedByUserId"`
	InitiatedByIdentityID string     `json:"initiatedByIdentityId,omitempty"`
	Mode                  string     `json:"mode"`
	Status                string     `json:"status"`
	SourceEmailSnapshot   string     `json:"sourceEmailSnapshot"`
	TargetEmailSnapshot   string     `json:"targetEmailSnapshot"`
	PreviewHash           string     `json:"previewHash"`
	ManifestJSON          string     `json:"manifestJson"`
	MergedAt              time.Time  `json:"mergedAt"`
	RolledBackAt          *time.Time `json:"rolledBackAt,omitempty"`
	RolledBackByUserID    string     `json:"rolledBackByUserId,omitempty"`
}

// UserMergeCategoryCounts holds per-category source entity counts surfaced in
// a dry-run merge preview.
type UserMergeCategoryCounts struct {
	Identities              int `json:"identities"`
	CredentialsRevoked      int `json:"credentialsRevoked"`
	GroupMemberships        int `json:"groupMemberships"`
	OwnedGroups             int `json:"ownedGroups"`
	RoleBindings            int `json:"roleBindings"`
	PolicyBindings          int `json:"policyBindings"`
	AccessConstraints       int `json:"accessConstraints"`
	EntitlementBindings     int `json:"entitlementBindings"`
	UsageReservations       int `json:"usageReservations"`
	VisitorExclusions       int `json:"visitorExclusions"`
	Agents                  int `json:"agents"`
	Projects                int `json:"projects"`
	DelegationEdges         int `json:"delegationEdges"`
	DelegationGrantsRevoked int `json:"delegationGrantsRevoked"`
	AgentHolds              int `json:"agentHolds"`
	Automations             int `json:"automations"`
	Secrets                 int `json:"secrets"`
	EnvVars                 int `json:"envVars"`
	Templates               int `json:"templates"`
	Skills                  int `json:"skills"`
	HarnessConfigs          int `json:"harnessConfigs"`
	SkillInjections         int `json:"skillInjections"`
	Conversations           int `json:"conversations"`
	Messages                int `json:"messages"`
	Notifications           int `json:"notifications"`
	DecisionsAndRequests    int `json:"decisionsAndRequests"`
	SingleRowTables         int `json:"singleRowTables"`
	VoiceRecords            int `json:"voiceRecords"`
}

// UserMergeKeyConflict describes a colliding user-scoped resource key/slug.
// Never contains secret values.
type UserMergeKeyConflict struct {
	Category          string `json:"category"`
	Key               string `json:"key"`
	DefaultResolution string `json:"defaultResolution"`
}

// UserMergeSingleRowConflict describes a single-row per-user table present on
// both source and target.
type UserMergeSingleRowConflict struct {
	Table        string `json:"table"`
	SourceActive bool   `json:"sourceActive,omitempty"`
	Warning      string `json:"warning"`
}

// UserMergeRoleBindingDigest captures a role binding for previewHash and
// anti-escalation evaluation.
type UserMergeRoleBindingDigest struct {
	RoleDefinitionID string     `json:"roleDefinitionId"`
	RoleName         string     `json:"roleName,omitempty"`
	ScopeType        string     `json:"scopeType"`
	ScopeID          string     `json:"scopeId"`
	MembershipKind   string     `json:"membershipKind,omitempty"`
	NotBefore        *time.Time `json:"notBefore,omitempty"`
	ExpiresAt        *time.Time `json:"expiresAt,omitempty"`
}

// UserMergeGroupMembershipDigest captures a group membership for previewHash
// and group-inherited privilege checks.
type UserMergeGroupMembershipDigest struct {
	GroupID string `json:"groupId"`
	Role    string `json:"role"`
}

// UserMergeSnapshot is the read-only dry-run state computed by
// InspectUserMergeState for a (source, target) pair.
type UserMergeSnapshot struct {
	Source                  *User
	Target                  *User
	SourceIdentities        []*ExternalIdentityBinding
	TargetIdentities        []*ExternalIdentityBinding
	SourceHasFederation     bool
	TargetHasFederation     bool
	SourceHasActiveDeletion bool
	TargetHasActiveDeletion bool
	SourceRunningAgentIDs   []string
	SourceRoleBindings      []UserMergeRoleBindingDigest
	TargetRoleBindings      []UserMergeRoleBindingDigest
	SourceGroupMemberships  []UserMergeGroupMembershipDigest
	TargetGroupMemberships  []UserMergeGroupMembershipDigest
	Counts                  UserMergeCategoryCounts
	KeyConflicts            []UserMergeKeyConflict
	SingleRowConflicts      []UserMergeSingleRowConflict
}

// UserMergeExecParams carries validated parameters for ExecuteUserMergeTx.
type UserMergeExecParams struct {
	SourceUserID        string
	TargetUserID        string
	ConflictResolutions map[string]string
	MergedPreferences   *UserPreferences
}

// UserMergeExecResult summarizes all mutations applied by ExecuteUserMergeTx
// for inclusion in user_merges.manifest_json and post-commit cleanup.
type UserMergeExecResult struct {
	Moved                       map[string]int               `json:"moved,omitempty"`
	Deduplicated                map[string]int               `json:"deduplicated,omitempty"`
	Dropped                     map[string]int               `json:"dropped,omitempty"`
	Renamed                     map[string]map[string]string `json:"renamed,omitempty"`
	Revoked                     map[string]int               `json:"revoked,omitempty"`
	DroppedSecretKeys           []string                     `json:"droppedSecretKeys,omitempty"`
	HistoricalDMConversationIDs []string                     `json:"historicalDmConversationIds,omitempty"`
}

// UserMergeStore manages duplicate-user merge inspection, transactional
// execution, and durable user_merges audit records.
type UserMergeStore interface {
	CreateUserMerge(ctx context.Context, m *UserMerge) error
	GetUserMergeBySource(ctx context.Context, sourceUserID string) (*UserMerge, error)
	GetUserMergeBySourceEmail(ctx context.Context, sourceEmail string) (*UserMerge, error)
	ListUserMerges(ctx context.Context, opts ListOptions) (*ListResult[UserMerge], error)
	InspectUserMergeState(ctx context.Context, sourceUserID, targetUserID string) (*UserMergeSnapshot, error)
	ExecuteUserMergeTx(ctx context.Context, params UserMergeExecParams) (*UserMergeExecResult, error)
}

// UserTerminalWorkspace is the persisted, per-user state of the terminal
// viewer's (/terminals) open-terminal rail: the ordered list of open agent
// IDs, plus which one was frontmost when it was last saved.
type UserTerminalWorkspace struct {
	UserID           string    `json:"userId"`
	AgentIDs         []string  `json:"agentIds"`         // ordered, lowercase canonical UUIDs
	FrontmostAgentID string    `json:"frontmostAgentId"` // "" when none
	Revision         int64     `json:"revision"`
	Updated          time.Time `json:"updatedAt"`
}

// UserTerminalWorkspaceStore provides durable, per-user persistence for the
// terminal viewer's open-terminal list. There is exactly one row per user.
// The store trusts its caller to have already validated agentIDs and
// frontmostAgentID (size bounds, UUID format, membership); see
// pkg/hub/handlers_user_terminal_workspace.go.
type UserTerminalWorkspaceStore interface {
	// GetUserTerminalWorkspace returns the saved workspace for userID.
	// Returns ErrNotFound when the user has never saved one.
	GetUserTerminalWorkspace(ctx context.Context, userID string) (*UserTerminalWorkspace, error)

	// PutUserTerminalWorkspace unconditionally upserts the workspace for
	// userID, keyed on user_id, incrementing revision atomically
	// (last-writer-wins: there is no expected-revision / compare-and-swap
	// parameter). Returns the stored row.
	PutUserTerminalWorkspace(ctx context.Context, userID string, agentIDs []string, frontmostAgentID string) (*UserTerminalWorkspace, error)
}

// UserExecContainer is a user's registered default execution container
// (ptone/scion#8817). There is at most one row per user.
type UserExecContainer struct {
	UserID    string    `json:"userId"`
	AgentID   string    `json:"agentId"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// UserExecContainerStore provides durable, per-user persistence for a user's
// default execution container registration. Writers are restricted to the
// session-only user API (PUT/DELETE /api/v1/users/me/exec-container) and user
// cascade delete.
type UserExecContainerStore interface {
	// GetUserExecContainer returns the registered execution container for
	// userID, or ErrNotFound when none is registered.
	GetUserExecContainer(ctx context.Context, userID string) (*UserExecContainer, error)

	// PutUserExecContainer atomically upserts the registered execution
	// container for userID (last-writer-wins) and returns the stored row.
	PutUserExecContainer(ctx context.Context, userID, agentID string) (*UserExecContainer, error)

	// DeleteUserExecContainer removes any registered execution container for
	// userID. It is idempotent and returns nil when no row exists.
	DeleteUserExecContainer(ctx context.Context, userID string) error
}

// AppSnapshotStore persists immutable Scion Application snapshot metadata.
type AppSnapshotStore interface {
	// EnsureAppSnapshot inserts snap if no row exists for snap.Digest; if a row
	// already exists for snap.Digest it returns the existing row unchanged.
	EnsureAppSnapshot(ctx context.Context, snap *AppSnapshot) (*AppSnapshot, error)

	// GetAppSnapshot retrieves an application snapshot by its canonical digest.
	// Returns ErrNotFound if absent.
	GetAppSnapshot(ctx context.Context, digest string) (*AppSnapshot, error)

	// ListAppSnapshots returns all recorded application snapshot metadata rows.
	ListAppSnapshots(ctx context.Context) ([]*AppSnapshot, error)

	// DeleteAppSnapshot removes a snapshot metadata row by digest.
	DeleteAppSnapshot(ctx context.Context, digest string) error
}

// AppResourceProvenance identifies a project-scoped resource row whose
// application provenance should be recorded on attach/adopt/replace.
type AppResourceProvenance struct {
	Kind         string // "template", "harness-config", "skill", "pre-start-hook", "env-var"
	ID           string // row UUID (for template/harness-config/skill/pre-start-hook)
	Key          string // env var key (for env-var)
	AppSlug      string // original app slug (empty if same as row slug)
	SourceURL    string // optional: template URI provenance when adopting a uri: template
	SourceCommit string // optional: resolved 40-hex commit SHA when adopting a uri: template
}

// ProjectAppBindingStore persists per-project Scion Application bindings.
type ProjectAppBindingStore interface {
	// CreateProjectAppBinding inserts a new binding for binding.ProjectID.
	// Returns ErrAlreadyExists if the project already has a binding.
	CreateProjectAppBinding(ctx context.Context, binding *ProjectAppBinding) (*ProjectAppBinding, error)

	// GetProjectAppBinding retrieves the binding for projectID, or ErrNotFound.
	GetProjectAppBinding(ctx context.Context, projectID string) (*ProjectAppBinding, error)

	// ListProjectAppBindings returns all project application bindings.
	ListProjectAppBindings(ctx context.Context) ([]*ProjectAppBinding, error)

	// UpdateProjectAppBindingCAS updates the binding for binding.ProjectID if
	// and only if its stored revision equals expectedRevision, incrementing
	// revision by 1. Returns ErrNotFound if no binding exists, or
	// ErrRevisionConflict if expectedRevision does not match.
	UpdateProjectAppBindingCAS(ctx context.Context, binding *ProjectAppBinding, expectedRevision int64) (*ProjectAppBinding, error)

	// SetProjectAppResourceProvenance marks the specified project-scoped rows as
	// managed_by="app" (with optional app_slug) inside a single transaction.
	// Preconditions enforced inside the transaction (fail-closed):
	//   1. ProjectAppBinding for projectID exists with apply_state == "applying".
	//   2. Every item.Kind is in the strict allowlist ("template", "harness-config",
	//      "skill", "pre-start-hook", "env-var"); unknown kinds return ErrInvalidInput.
	//   3. Every project-scoped update (including sensitive == false for env-var)
	//      asserts affected == 1; otherwise the transaction rolls back and returns ErrNotFound.
	SetProjectAppResourceProvenance(ctx context.Context, projectID string, items []AppResourceProvenance) error

	// DetachProjectApp atomically clears managed_by and app_slug on all
	// app-managed rows for projectID (templates, harness configs, skills,
	// skill injections, pre-start hooks, env vars) and deletes the project's
	// app binding row if its stored revision equals expectedRevision (when
	// expectedRevision > 0). Returns ErrNotFound if no binding exists, or
	// ErrRevisionConflict if expectedRevision does not match.
	DetachProjectApp(ctx context.Context, projectID string, expectedRevision int64) error

	// DeleteProjectAppBinding deletes the binding for projectID (idempotent on ErrNotFound).
	DeleteProjectAppBinding(ctx context.Context, projectID string) error
}

// Personal delegate kinds and pending reply states (ptone/scion#12181).
const (
	PersonalDelegateKindLiveAgent = "live_agent"

	DelegateReplyStatePending      = "pending"
	DelegateReplyStatePresented    = "presented"
	DelegateReplyStateAcknowledged = "acknowledged"
	DelegateReplyStateRevoked      = "revoked"

	DelegateReplyAckReasonCompleted = "completed"
	DelegateReplyAckReasonDismissed = "dismissed"

	DelegateReplyRecapOutcomeCompleted = "completed"
	DelegateReplyRecapOutcomeStopped   = "stopped"

	// DefaultMaxDelegatePendingReplies bounds containerless pending reply
	// queue depth per owner/delegate so a runaway agent cannot exhaust Hub
	// storage or session buffers.
	DefaultMaxDelegatePendingReplies = 100

	// DefaultDelegatePendingReplyTTL is the maximum age of an unacknowledged
	// delegate pending reply before it is expired to revoked so stale or
	// inaccessible replies cannot permanently wedge a delegate's queue.
	DefaultDelegatePendingReplyTTL = 24 * time.Hour

	// DefaultDelegateSettledReplyRetention is how long settled (acknowledged or
	// revoked) delegate reply rows are retained before pruning.
	DefaultDelegateSettledReplyRetention = 7 * 24 * time.Hour
)

// PersonalDelegate represents a user-owned, containerless personal delegate
// principal (one stable record per owning user).
type PersonalDelegate struct {
	ID                 string            `json:"id"`
	OwnerUserID        string            `json:"ownerUserId"`
	Kind               string            `json:"kind"`
	DisplayName        string            `json:"displayName"`
	Config             map[string]string `json:"config,omitempty"`
	ReplyStateRevision int64             `json:"replyStateRevision"`
	CreatedAt          time.Time         `json:"createdAt"`
	UpdatedAt          time.Time         `json:"updatedAt"`
}

// DelegatePendingReply represents an agent reply durably persisted for
// containerless delivery to a user's personal delegate.
type DelegatePendingReply struct {
	ID                    string     `json:"id"`
	DelegateID            string     `json:"delegateId"`
	OwnerUserID           string     `json:"ownerUserId"`
	ConversationID        string     `json:"conversationId"`
	MessageID             string     `json:"messageId"`
	SenderAgentID         string     `json:"senderAgentId"`
	SenderAgentSlug       string     `json:"senderAgentSlug"`
	ProjectID             string     `json:"projectId,omitempty"`
	State                 string     `json:"state"`
	AckReason             string     `json:"ackReason,omitempty"`
	CreatedAt             time.Time  `json:"createdAt"`
	PresentedAt           *time.Time `json:"presentedAt,omitempty"`
	AcknowledgedAt        *time.Time `json:"acknowledgedAt,omitempty"`
	RecappedAt            *time.Time `json:"recappedAt,omitempty"`
	RecapOutcome          string     `json:"recapOutcome,omitempty"`
	FirstCompletedAt      *time.Time `json:"firstCompletedAt,omitempty"`
	VoiceHistoryClearedAt *time.Time `json:"voiceHistoryClearedAt,omitempty"`
	CreatedRevision       int64      `json:"createdRevision"`
	UpdatedRevision       int64      `json:"updatedRevision"`
}

// EffectiveFirstCompletedAt returns the write-once first completed playback
// timestamp, falling back to legacy completed rows whose first_completed_at
// column predated the additive migration.
func (r DelegatePendingReply) EffectiveFirstCompletedAt() *time.Time {
	if r.FirstCompletedAt != nil {
		return r.FirstCompletedAt
	}
	if r.State == DelegateReplyStateAcknowledged && r.AckReason == DelegateReplyAckReasonCompleted {
		if r.AcknowledgedAt != nil {
			return r.AcknowledgedAt
		}
		t := r.CreatedAt
		return &t
	}
	return nil
}

// DelegateReplyAckOutcome classifies the durable outcome of an ack mutation.
type DelegateReplyAckOutcome string

const (
	DelegateReplyAckOutcomeCompleted        DelegateReplyAckOutcome = "completed"
	DelegateReplyAckOutcomeDismissed        DelegateReplyAckOutcome = "dismissed"
	DelegateReplyAckOutcomeAcknowledged     DelegateReplyAckOutcome = "acknowledged"
	DelegateReplyAckOutcomeAlreadyCompleted DelegateReplyAckOutcome = "already_completed"
	DelegateReplyAckOutcomeAlreadyDismissed DelegateReplyAckOutcome = "already_dismissed"
)

// DelegateReplyAckResult captures the post-mutation state of a single reply ack.
type DelegateReplyAckResult struct {
	ReplyID          string
	MessageID        string
	State            string
	Outcome          DelegateReplyAckOutcome
	FirstCompletedAt *time.Time
	Revision         int64
	Mutated          bool
}

// BulkDismissDelegateRepliesInput scopes a snapshot or explicit-ID bulk dismiss.
type BulkDismissDelegateRepliesInput struct {
	OwnerUserID      string
	DelegateID       string
	AllowedReplyIDs  []string
	AsOfRevision     int64
	KnownReplyIDs    []string
	ExplicitReplyIDs []string
	At               time.Time
}

// BulkDismissDelegateRepliesResult reports the durable outcome of a bulk dismiss.
type BulkDismissDelegateRepliesResult struct {
	Revision                   int64
	DismissedIDs               []string
	DismissedMessageIDs        []string
	AlreadyCompletedIDs        []string
	AlreadyCompletedMessageIDs []string
	AlreadyDismissedIDs        []string
}

// ClearPlayedDelegateRepliesInput scopes a snapshot or explicit-ID clear-played mutation.
type ClearPlayedDelegateRepliesInput struct {
	OwnerUserID      string
	DelegateID       string
	AllowedReplyIDs  []string
	AsOfRevision     int64
	KnownReplyIDs    []string
	ExplicitReplyIDs []string
	At               time.Time
}

// ClearPlayedDelegateRepliesResult reports the durable outcome of clearing played history.
type ClearPlayedDelegateRepliesResult struct {
	Revision          int64
	ClearedIDs        []string
	ClearedMessageIDs []string
}

// PersonalDelegateStore persists user-owned personal delegates and their
// bounded containerless pending reply queues.
type PersonalDelegateStore interface {
	// GetOrCreatePersonalDelegate returns the one stable personal delegate
	// owned by ownerUserID, creating it idempotently if absent.
	GetOrCreatePersonalDelegate(ctx context.Context, ownerUserID string) (*PersonalDelegate, error)

	// GetPersonalDelegate returns the personal delegate with the given ID, or
	// ErrNotFound if absent.
	GetPersonalDelegate(ctx context.Context, delegateID string) (*PersonalDelegate, error)

	// GetPersonalDelegateByOwner returns the personal delegate owned by
	// ownerUserID, or ErrNotFound if absent.
	GetPersonalDelegateByOwner(ctx context.Context, ownerUserID string) (*PersonalDelegate, error)

	// DeletePersonalDelegateByOwner deletes the personal delegate owned by
	// ownerUserID (idempotent when absent).
	DeletePersonalDelegateByOwner(ctx context.Context, ownerUserID string) error

	// EnqueueDelegateReply durably persists a pending reply for a delegate.
	// When maxPending > 0 and the delegate already has at least maxPending
	// active (pending or presented) replies, returns ErrDelegateReplyQueueFull.
	EnqueueDelegateReply(ctx context.Context, reply *DelegatePendingReply, maxPending int) error

	// ListDelegatePendingReplies returns active (pending or presented) replies
	// for delegateID in arrival order (created_at ASC), capped by limit (<= 0
	// defaults to DefaultMaxDelegatePendingReplies).
	ListDelegatePendingReplies(ctx context.Context, delegateID string, limit int) ([]DelegatePendingReply, error)

	// ListDelegateCompletedReplies returns settled replies for delegateID with
	// state == "acknowledged" and explicit ack_reason == "completed" created at
	// or after since, ordered newest first (created_at DESC, id DESC), capped
	// by limit.
	ListDelegateCompletedReplies(ctx context.Context, delegateID string, since time.Time, limit int) ([]DelegatePendingReply, error)

	// ListDelegateRepliesForRecall returns replies for delegateID in every
	// state (pending, presented, acknowledged with any reason, revoked) created
	// at or after since, newest first (created_at DESC, id DESC), capped by
	// limit. A non-empty senderAgentID narrows the result to that agent. It is
	// read-only: unlike the presentation path it never marks a row presented or
	// acknowledged. A revoked row is a reply whose pending TTL expired unheard;
	// access changes are never written to this table, they are re-authorized at
	// read time by the caller.
	ListDelegateRepliesForRecall(ctx context.Context, delegateID, senderAgentID string, since time.Time, limit int) ([]DelegatePendingReply, error)

	// GetDelegatePendingReply returns a single delegate reply by ID, or
	// ErrNotFound if absent.
	GetDelegatePendingReply(ctx context.Context, replyID string) (*DelegatePendingReply, error)

	// GetDelegatePendingReplyByMessageID returns the single delegate reply row
	// matching (delegateID, messageID), or ErrNotFound if absent. Read-only.
	GetDelegatePendingReplyByMessageID(ctx context.Context, delegateID, messageID string) (*DelegatePendingReply, error)

	// MarkDelegateReplyPresented transitions a pending reply to presented and
	// records presented_at. Idempotent if already presented. A reply that is
	// already acknowledged is a no-op success: it never moves backwards.
	// Returns ErrNotFound if absent or revoked (never completed).
	MarkDelegateReplyPresented(ctx context.Context, replyID string, at time.Time) error

	// AckDelegateReply transitions a pending or presented reply to acknowledged
	// and records acknowledged_at and optional ack_reason ("completed" or
	// "dismissed"). First completion (first_completed_at / completed) is never
	// overwritten by dismissal; completed never overwrites dismissed; revoked
	// rows are never overwritten and return ErrNotFound.
	AckDelegateReply(ctx context.Context, replyID string, at time.Time, reason string) error

	// AckDelegateReplyWithResult performs the same transition as AckDelegateReply
	// and returns the resulting outcome, first_completed_at, and delegate revision.
	AckDelegateReplyWithResult(ctx context.Context, replyID string, at time.Time, reason string) (*DelegateReplyAckResult, error)

	// BulkDismissDelegateReplies dismisses authorized pending/presented replies
	// within a snapshot (created_revision <= as_of_revision OR id IN known_reply_ids)
	// or explicit retry set without touching already-completed rows or later arrivals.
	BulkDismissDelegateReplies(ctx context.Context, in BulkDismissDelegateRepliesInput) (*BulkDismissDelegateRepliesResult, error)

	// ClearPlayedDelegateReplies hides already-completed replies from Voice
	// history by setting voice_history_cleared_at without modifying messages,
	// first_completed_at, state, ack_reason, or pending/presented rows.
	ClearPlayedDelegateReplies(ctx context.Context, in ClearPlayedDelegateRepliesInput) (*ClearPlayedDelegateRepliesResult, error)

	// MarkDelegateRepliesRecapped records recapped_at and recap_outcome
	// ("completed" or "stopped") for active (pending or presented) rows whose
	// recapped_at is still NULL. Never modifies state, ack_reason, acknowledged,
	// or revoked rows; idempotent on retries.
	MarkDelegateRepliesRecapped(ctx context.Context, replyIDs []string, at time.Time, outcome string) (int, error)

	// PurgeDelegateRepliesByOwner deletes all pending/presented replies owned
	// by ownerUserID (used on user suspension and deletion) and returns the
	// number of deleted rows.
	PurgeDelegateRepliesByOwner(ctx context.Context, ownerUserID string) (int, error)

	// SweepDelegateReplies expires active (pending or presented) replies older
	// than pendingTTL to state "revoked" and deletes settled (acknowledged or
	// revoked) replies older than settledRetention for delegateID (or across
	// all delegates when delegateID is empty).
	SweepDelegateReplies(ctx context.Context, delegateID string, now time.Time, pendingTTL, settledRetention time.Duration) (expired int, pruned int, err error)

	// ConversationHasDelegateMessage reports whether conversationID contains at
	// least one persisted message sent by delegate:<delegateID>. Used to
	// enforce the Phase 1 reply-only invariant on delegate DMs.
	ConversationHasDelegateMessage(ctx context.Context, conversationID, delegateID string) (bool, error)
}

// PresenceStore manages Scion-wide user presence leases and materialized
// coarse states (ptone/scion#12774). Exposed via (*CompositeStore).Presence()
// rather than embedded in store.Store.
type PresenceStore interface {
	// UpsertPresenceLease atomically upserts (userID, clientID), enforces the
	// per-user maxLeases cap (evicting oldest updated_at on overflow), and
	// recomputes effective state across non-expired leases.
	UpsertPresenceLease(ctx context.Context, userID, clientID string, state PresenceState, sessionGen int64, now, expiresAt time.Time, maxLeases int) (PresenceTransition, error)

	// UpsertPresenceLeaseWithHysteresis performs UpsertPresenceLease and, when
	// triggerEligible is true, computes a pending debounced online trigger edge
	// (active-only, subject to onlineCooldown) without committing debounced_online
	// or edge_seq yet. Callers must enqueue the edge first and then call
	// CommitPresenceOnlineEdge.
	UpsertPresenceLeaseWithHysteresis(ctx context.Context, userID, clientID string, state PresenceState, sessionGen int64, now, expiresAt time.Time, maxLeases int, triggerEligible bool, onlineCooldown time.Duration) (PresenceTransition, error)

	// CommitPresenceOnlineEdge atomically commits debounced_online=true and
	// edge_seq=edgeSeq for userID after the online trigger edge has been
	// durably enqueued.
	CommitPresenceOnlineEdge(ctx context.Context, userID string, edgeSeq int64, now time.Time) error

	// DeletePresenceLease deletes a single (userID, clientID) lease and
	// recomputes effective state from remaining non-expired leases.
	DeletePresenceLease(ctx context.Context, userID, clientID string, now time.Time) (PresenceTransition, error)

	// ClearUserPresence deletes all leases for userID and transitions
	// user_presence_states to offline. When resetHysteresis is true, also
	// clears reserved debounced_online and pending_offline_at columns.
	ClearUserPresence(ctx context.Context, userID string, now time.Time, resetHysteresis bool) (PresenceTransition, error)

	// ResetUserPresenceHysteresis silently clears debounced_online and
	// pending_offline_at for userID without modifying leases or coarse state
	// (used when a user switches visibility from shared_projects to users_only).
	ResetUserPresenceHysteresis(ctx context.Context, userID string, now time.Time) error

	// DeleteUserPresenceData hard-deletes all user_presence_leases and
	// user_presence_states rows for userID (used in account deletion and
	// user-merge cascades).
	DeleteUserPresenceData(ctx context.Context, userID string) error

	// SweepExpiredPresenceLeases deletes up to batchSize leases with
	// expires_at <= now under a transaction-scoped Postgres advisory lock
	// (no-op on SQLite) and recomputes effective state for affected users.
	SweepExpiredPresenceLeases(ctx context.Context, now time.Time, batchSize int) ([]PresenceTransition, error)

	// ListDuePresenceOfflineEdges returns up to batchSize pending offline
	// trigger edges whose debounced_online is true, state is non-active, and
	// pending_offline_at <= now, without flipping hysteresis state. Callers must
	// enqueue the edge first and then call CommitPresenceOfflineEdge.
	ListDuePresenceOfflineEdges(ctx context.Context, now time.Time, batchSize int) ([]PresenceTriggerEdge, error)

	// CommitPresenceOfflineEdge atomically commits debounced_online=false,
	// clears pending_offline_at, and advances edge_seq=edgeSeq for userID after
	// the offline trigger edge has been durably enqueued.
	CommitPresenceOfflineEdge(ctx context.Context, userID string, edgeSeq int64, now time.Time) error

	// GetUserPresenceState returns the current effective state for userID from
	// non-expired leases (active > away > offline).
	GetUserPresenceState(ctx context.Context, userID string, now time.Time) (PresenceState, error)

	// GetProjectPresenceStates returns active/away states for active members
	// of projectID who have active user status and compatible visibility
	// (shared_projects for agents; shared_projects or users_only for humans).
	// Offline, hidden, and non-active users are omitted.
	GetProjectPresenceStates(ctx context.Context, projectID string, now time.Time, callerIsAgent bool) (map[string]PresenceState, error)

	// ListUserActiveProjectIDs returns the project IDs in which userID holds
	// an active membership (RoleDefinition.ConfersProjectMembership).
	ListUserActiveProjectIDs(ctx context.Context, userID string) ([]string, error)

	// ListUserPresenceLeases returns all stored leases for userID.
	ListUserPresenceLeases(ctx context.Context, userID string) ([]*UserPresenceLease, error)
}

// VoiceConfirmAuthority is one consistent read of a user's saved spoken-send
// confirmation preference and revision together with the Hub voice policy and
// its revision (ptone/scion#12763). Preference is nil when unset, which
// resolves to confirmation on.
type VoiceConfirmAuthority struct {
	Preference              *bool
	PrefRevision            int64
	HubRequiresConfirmation bool
	PolicyRevision          int64
}

// VoiceConfirmAuthorityReader is an optional store capability. A store that
// cannot provide the consistent read must not implement it; callers then fail
// closed.
type VoiceConfirmAuthorityReader interface {
	ReadVoiceConfirmAuthority(ctx context.Context, userID string) (VoiceConfirmAuthority, error)
}
