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

package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// ---------------------------------------------------------------------------
// ProjectDeletionService — RS3 bounded domain service
//
// Project deletion flows through this service. The HTTP handler validates
// transport input and delegates; it never directly performs authorization,
// cascading deletes, or audit for project deletion.
//
// The service implements:
//   - Fail-closed authorization composition (base permission + ownership/ancestry)
//   - Protected target governance (direct owner or super-admin)
//   - Actor status/credential ceiling enforcement
//   - Atomic security state and audit within a transaction
//   - Explicit external effect ordering with failure contracts
//   - Concurrency serialization via project lock
//   - Idempotent handling of already-deleted targets
//   - Stable denial codes (lower_snake_case)
// ---------------------------------------------------------------------------

// ProjectDeletionService is the bounded domain service for project deletion.
type ProjectDeletionService struct {
	store            store.Store
	authz            *AuthzService
	logger           *slog.Logger
	nowFunc          func() time.Time
	onProjectDeleted func(projectID string)
}

// NewProjectDeletionService creates a new ProjectDeletionService.
func NewProjectDeletionService(
	s store.Store,
	authz *AuthzService,
	logger *slog.Logger,
) *ProjectDeletionService {
	return &ProjectDeletionService{
		store:   s,
		authz:   authz,
		logger:  logger,
		nowFunc: time.Now,
	}
}

// ---------------------------------------------------------------------------
// Request / Result / Decision types
// ---------------------------------------------------------------------------

// ProjectDeleteRequest describes a project deletion request.
type ProjectDeleteRequest struct {
	ProjectID string
	Actor     UserIdentity
	// Force deletes the project even while it has agents whose runtime
	// deletion is not confirmed (see checkProjectAgentsDeletedTx): their
	// records are removed with the project and their runtime deletes are
	// dispatched best-effort afterwards.
	Force bool
}

// ProjectDeleteDecision captures the authorization/governance outcome.
type ProjectDeleteDecision struct {
	Allowed    bool
	DenialCode string
	Reason     string
	HTTPStatus int
	// Details carries structured denial context. The credential refusal
	// sets the session-only reason fields (session_only_gate.go), and the
	// 409 refusal while agents remain sets agents and truncated
	// (project_delete_agents_guard.go); every other denial leaves it nil.
	Details map[string]interface{}
}

// ProjectDeleteResult is the outcome of a successful project deletion.
type ProjectDeleteResult struct {
	Project        *store.Project // The project record before deletion.
	CascadeSummary CascadeSummary // Summary of cascade-deleted state.
	// PendingSecretValueRefs are the held values of the deleted pending
	// secrets, for the caller to release with the secret backend after
	// the commit.
	PendingSecretValueRefs []string
	// AgentSecretKeys maps each deleted project agent's ID to the key names of
	// its agent-scoped secrets that were removed in the transaction, for
	// best-effort post-commit external backend cleanup (removeAgentScopedSecrets).
	AgentSecretKeys map[string][]string
	// ProjectSecretKeys lists the key names of project-scoped secrets (including
	// internal secrets such as SCION_GIT_SSH_KEY) whose DB rows were removed in
	// the transaction, for best-effort post-commit external backend cleanup.
	ProjectSecretKeys []string
}

// CascadeSummary records what was cascade-deleted in the transaction.
type CascadeSummary struct {
	RoleBindings      int `json:"role_bindings_deleted"`
	Groups            int `json:"groups_deleted"`
	Secrets           int `json:"secrets_deleted"`
	EnvVars           int `json:"env_vars_deleted"`
	SkillInjections   int `json:"skill_injections_deleted"`
	GCPServiceAccts   int `json:"gcp_service_accounts_deleted"`
	Templates         int `json:"templates_deleted"`
	HarnessConfigs    int `json:"harness_configs_deleted"`
	UserAccessTokens  int `json:"user_access_tokens_deleted"`
	Schedules         int `json:"schedules_deleted"`
	Triggers          int `json:"triggers_deleted"`
	AgentCredentials  int `json:"agent_credentials_deleted"`
	LifecycleHooks    int `json:"lifecycle_hooks_deleted"`
	PreStartHooks     int `json:"pre_start_hooks_deleted"`
	ProjectProviders  int `json:"project_providers_deleted"`
	ProjectSyncStates int `json:"project_sync_states_deleted"`
	DelegationEdges   int `json:"delegation_edges_deactivated"`
	// ProjectVisitorRules is the number of project visitor rules deleted;
	// their bindings and exclusions are deleted with them.
	ProjectVisitorRules int `json:"project_visitor_rules_deleted"`
	// DelegationEdgeOpID is the operation ID stamped on every edge
	// deactivated by the delete; empty when no edge was deactivated.
	DelegationEdgeOpID string `json:"delegation_edge_op_id,omitempty"`
	// AgentDelegationGrants is the number of agent delegation grants of
	// the project's agents revoked by the delete; their credentials are
	// revoked with them.
	AgentDelegationGrants int `json:"agent_delegation_grants_revoked"`
	// PendingSecrets is the number of pending secrets written from the
	// project that were deleted.
	PendingSecrets int `json:"pending_secrets_deleted"`

	// pendingSecretValueRefs are the value refs of the deleted pending
	// secrets (never serialized).
	pendingSecretValueRefs []string
	// agentSecretKeys maps agent ID -> deleted agent-scope secret keys
	// (never serialized).
	agentSecretKeys map[string][]string
	// projectSecretKeys lists deleted project-scope secret keys (including
	// internal secrets) for post-commit external backend cleanup (never serialized).
	projectSecretKeys []string
}

// ---------------------------------------------------------------------------
// Denial codes for project deletion
// ---------------------------------------------------------------------------

const (
	// ErrCodeProjectDeleteForbidden indicates the actor lacks authority to
	// delete the project.
	ErrCodeProjectDeleteForbidden = "forbidden"

	// ErrCodeUserSuspended indicates the actor's account is suspended.
	ErrCodeUserSuspended = "user_suspended"

	// ErrCodeCredentialInsufficient indicates the credential does not meet
	// the requirements for project deletion.
	ErrCodeCredentialInsufficient = "credential_insufficient"
)

// ---------------------------------------------------------------------------
// Core deletion operation
// ---------------------------------------------------------------------------

// Delete performs a governed project deletion with authorization, atomic
// security-state cleanup, and audit. External effects (broker dispatch,
// filesystem, quota) are NOT performed here — they are the caller's
// responsibility after a successful return, with explicit ordering.
//
// The method:
//  1. Resolves the target project (fail-closed on not-found).
//  2. Checks actor status (not suspended).
//  3. Checks base permission (project.delete).
//  4. Enforces ownership/ancestry governance.
//  5. Checks credential ceiling (session JWT only, no scoped UAT/agent).
//  6. Acquires the project membership lock for serialization.
//  7. Re-evaluates authority under lock (TOCTOU closure).
//  8. Locks the project's agent rows (PostgreSQL: FOR UPDATE, by ID) and,
//     unless req.Force, refuses with 409 while any agent's runtime
//     deletion is not confirmed.
//  9. Performs security-relevant cascading deletes within the transaction.
//  10. Deletes the project row.
//  11. Writes the atomic audit record.
//
// Returns (result, nil) on success, (nil, decision) on denial.
func (svc *ProjectDeletionService) Delete(ctx context.Context, req ProjectDeleteRequest) (*ProjectDeleteResult, *ProjectDeleteDecision) {
	// 1. Resolve the target project.
	project, err := svc.store.GetProject(ctx, req.ProjectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			// Non-oracular: deleted/nonexistent targets return 404 uniformly
			// for authorized callers. Since we haven't checked authorization
			// yet, return 404 which is indistinguishable from "unauthorized"
			// for external callers (no existence oracle).
			return nil, &ProjectDeleteDecision{
				Allowed:    false,
				DenialCode: ErrCodeNotFound,
				Reason:     "project not found",
				HTTPStatus: 404,
			}
		}
		svc.logger.Error("failed to resolve project for deletion",
			"project_id", req.ProjectID, "error", err)
		return nil, &ProjectDeleteDecision{
			Allowed:    false,
			DenialCode: ErrCodeProjectDeleteForbidden,
			Reason:     "internal error resolving project",
			HTTPStatus: 500,
		}
	}

	// 2. Check actor status — suspended users cannot delete projects.
	// Runs before the permission check, which denies every account that is
	// not active, so a suspended actor keeps its own denial code.
	if err := svc.checkActorStatus(ctx, req.Actor.ID()); err != nil {
		return nil, err
	}

	// 3. Check base permission (project.delete) via the authz evaluator.
	if svc.authz != nil {
		resource := Resource{
			Type:    "project",
			ID:      project.ID,
			OwnerID: project.OwnerID,
			Labels:  project.Labels,
		}
		decision := svc.authz.CheckAccess(ctx, req.Actor, resource, ActionDelete)
		if !decision.Allowed {
			return nil, &ProjectDeleteDecision{
				Allowed:    false,
				DenialCode: ErrCodeProjectDeleteForbidden,
				Reason:     "insufficient permissions for project deletion",
				HTTPStatus: 403,
			}
		}
	}

	// 4. Enforce ownership/ancestry governance.
	// Project deletion requires the actor to be:
	//   - A direct project owner (active binding), OR
	//   - A super-admin (system-scoped)
	// Hub-admin is denied at base permission (lacks project.delete).
	// Group-derived ownership does NOT confer deletion authority.
	govDecision := svc.checkDeletionGovernance(ctx, req)
	if !govDecision.Allowed {
		return nil, &govDecision
	}

	// 5. Credential ceiling — project deletion is restricted to full session.
	// Scoped UATs and agent JWTs are not admitted.
	// Dev credentials (local development mode) are equivalent to interactive.
	// Session-only with the IRREVERSIBLE_CASCADE reason.
	credential := GetCredentialContextFromContext(ctx)
	if credential.Kind != "" && credential.Kind != CredentialKindInteractive && credential.Kind != CredentialKindDev {
		return nil, &ProjectDeleteDecision{
			Allowed:    false,
			DenialCode: ErrCodeCredentialInsufficient,
			Reason:     "project deletion requires a full session credential",
			HTTPStatus: 403,
			Details:    sessionOnlyDenialDetails(authzop.ReasonIrreversibleCascade),
		}
	}

	// Pre-compute super-admin status outside the transaction.
	// Super-admin is a system-scoped binding (not project-scoped), so it is
	// unaffected by the project lock and safe to read outside the tx.
	// Reading it inside the tx would deadlock on SQLite's single-connection
	// pool because svc.authz uses the outer store, which shares the same
	// connection the transaction holds.
	isSuperAdmin := false
	if svc.authz != nil {
		isSuperAdmin = svc.authz.IsSystemAdmin(ctx, req.Actor.ID())
	}

	// 6–11. Transactional phase: lock, re-check, lock agents, cascade,
	// delete, audit.
	var result *ProjectDeleteResult
	txErr := svc.store.WithTx(ctx, func(tx store.Store) error {
		// 6. Acquire project-scoped serialization lock.
		if err := tx.LockProjectForMembership(ctx, req.ProjectID); err != nil {
			return fmt.Errorf("lock project for deletion: %w", err)
		}

		// 7. Re-evaluate governance under lock to close TOCTOU window.
		// A concurrent role change that commits between the pre-lock check
		// and lock acquisition is visible here.
		// Super-admin status is pre-computed; only project-scoped ownership
		// is re-evaluated from the transactional store.
		reGov := svc.checkDeletionGovernanceFromStore(ctx, tx, req, isSuperAdmin)
		if !reGov.Allowed {
			// The deletion decision travels in a MembershipDecision on
			// purpose: ProjectDeleteDecision has exactly the four fields
			// below, and all four are copied back after WithTx. DenialCode
			// is hard-coded to ErrCodeProjectDeleteForbidden so the response
			// stays byte-identical to the pre-change behaviour.
			return asGovernanceDenial(MembershipDecision{
				Allowed:    false,
				DenialCode: ErrCodeProjectDeleteForbidden,
				Reason:     reGov.Reason,
				HTTPStatus: reGov.HTTPStatus,
			})
		}

		// 8. Lock the project's agent rows (PostgreSQL: FOR UPDATE, in
		// agent-ID order) before the cascade deletes any group or
		// membership. A project-scoped group can contain agent memberships,
		// and purge, finalize-hard and DeleteAgent lock the agent before
		// deleting its memberships; deleting memberships first here would
		// invert that order and could deadlock (40P01). DeleteProject below
		// re-locks the same rows in the same order, which is a no-op. A
		// concurrent user delete locks the groups the user owns before the
		// user's memberships (DeleteGroupMembershipsForUser), matching the
		// cascade's group-row-then-memberships order below.
		if err := tx.LockProjectAgents(ctx, req.ProjectID); err != nil {
			return fmt.Errorf("lock project agents for deletion: %w", err)
		}
		// 8b. Refuse while agents remain whose runtime deletion is not
		// confirmed, unless forced (ptone/scion#4811).
		if !req.Force {
			if err := checkProjectAgentsDeletedTx(ctx, tx, req.ProjectID); err != nil {
				return err
			}
		}

		// 9. Cascade security-relevant state within the transaction.
		cascadeSummary, err := svc.cascadeSecurityState(ctx, tx, req.ProjectID)
		if err != nil {
			return fmt.Errorf("cascade security state: %w", err)
		}

		// 10. Delete the project row.
		if err := tx.DeleteProject(ctx, req.ProjectID); err != nil {
			return fmt.Errorf("delete project: %w", err)
		}

		// 11. Write atomic audit record with before and after state.
		afterJSON, _ := json.Marshal(cascadeSummary)
		auditRecord := &store.MutationAuditRecord{
			MutationType: "project_delete",
			TargetType:   "project",
			TargetID:     project.ID,
			BeforeSummary: marshalDeletionAuditJSON(map[string]string{
				"project_id":   project.ID,
				"project_name": project.Name,
				"project_slug": project.Slug,
				"owner_id":     project.OwnerID,
			}),
			AfterSummary: string(afterJSON),
		}
		if err := svc.createAuditRecord(ctx, tx, auditRecord); err != nil {
			return fmt.Errorf("audit record: %w", err)
		}

		result = &ProjectDeleteResult{
			Project:                project,
			CascadeSummary:         cascadeSummary,
			PendingSecretValueRefs: cascadeSummary.pendingSecretValueRefs,
			AgentSecretKeys:        cascadeSummary.agentSecretKeys,
			ProjectSecretKeys:      cascadeSummary.projectSecretKeys,
		}
		return nil
	})

	if txErr != nil {
		var agentsErr *projectHasAgentsDeleteError
		if errors.As(txErr, &agentsErr) {
			return nil, agentsErr.decision()
		}
		// Governance denial re-evaluated under lock.
		var gdErr *governanceDenialError
		if errors.As(txErr, &gdErr) {
			return nil, &ProjectDeleteDecision{
				Allowed:    false,
				DenialCode: gdErr.decision.DenialCode,
				Reason:     gdErr.decision.Reason,
				HTTPStatus: gdErr.decision.HTTPStatus,
			}
		}
		if errors.Is(txErr, store.ErrWorkspaceMigrationInProgress) {
			return nil, &ProjectDeleteDecision{
				Allowed:    false,
				DenialCode: "workspace_migration_in_progress",
				Reason:     "A workspace migration is in progress for this project; retry after it completes",
				HTTPStatus: 409,
			}
		}
		svc.logger.Error("project deletion transaction failed",
			"project_id", req.ProjectID, "error", txErr)
		return nil, &ProjectDeleteDecision{
			Allowed:    false,
			DenialCode: ErrCodeProjectDeleteForbidden,
			Reason:     "project deletion failed",
			HTTPStatus: 500,
		}
	}

	if svc.onProjectDeleted != nil {
		svc.onProjectDeleted(req.ProjectID)
	}

	// The project's storage (its tree on the shared project storage, the
	// legacy slug-keyed trees naming it, and its object-storage prefix) is
	// removed by the caller after this commit, best-effort and audited
	// (Server.startProjectStorageCleanup, ptone/scion#5835): the DB row is
	// the source of truth for "the project is deleted", and a storage
	// failure never rolls it back.
	return result, nil
}

// ---------------------------------------------------------------------------
// Governance checks
// ---------------------------------------------------------------------------

// checkDeletionGovernance evaluates ownership/ancestry governance for project
// deletion. Uses the pre-lock store (initial check).
func (svc *ProjectDeletionService) checkDeletionGovernance(ctx context.Context, req ProjectDeleteRequest) ProjectDeleteDecision {
	actorID := req.Actor.ID()

	// Super-admin bypasses project-level governance.
	// Hub-admin is intentionally excluded — it lacks project.delete in the
	// frozen policy and should not silently bypass governance if the base
	// permission set later changes. Defense-in-depth: only explicit
	// super-admin may skip direct ownership.
	if svc.authz != nil {
		if svc.authz.IsSystemAdmin(ctx, actorID) {
			return ProjectDeleteDecision{Allowed: true}
		}
	}

	// Direct project owner check.
	if svc.authz != nil && svc.authz.IsProjectOwner(ctx, actorID, req.ProjectID) {
		return ProjectDeleteDecision{Allowed: true}
	}

	// Group-derived admin/member: denied. Stale OwnerID: denied.
	return ProjectDeleteDecision{
		Allowed:    false,
		DenialCode: ErrCodeProjectDeleteForbidden,
		Reason:     "only direct project owners or super-admins can delete projects",
		HTTPStatus: 403,
	}
}

// checkDeletionGovernanceFromStore re-evaluates governance from the
// transactional store after lock acquisition (TOCTOU closure).
// The isSuperAdmin flag is pre-computed outside the transaction to avoid
// accessing svc.authz (which uses the outer store) from inside the tx,
// which would deadlock on SQLite's single-connection pool.
func (svc *ProjectDeletionService) checkDeletionGovernanceFromStore(ctx context.Context, tx store.Store, req ProjectDeleteRequest, isSuperAdmin bool) ProjectDeleteDecision {
	// Super-admin bypass: pre-computed outside the transaction since
	// super-admin is system-scoped, not project-scoped.
	if isSuperAdmin {
		return ProjectDeleteDecision{Allowed: true}
	}

	// Re-evaluate direct ownership from the transactional store.
	actorID := req.Actor.ID()
	now := svc.nowFunc()
	bindings, err := tx.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, actorID)
	if err != nil {
		return ProjectDeleteDecision{
			Allowed:    false,
			DenialCode: ErrCodeProjectDeleteForbidden,
			Reason:     "authority lookup failed under lock",
			HTTPStatus: 500,
		}
	}
	// Unclamped read (the tx store): apply the test identity clamps.
	if bindings, err = hubClampBindingsForUser(ctx, tx, svc.authz, actorID, bindings); err != nil {
		return ProjectDeleteDecision{
			Allowed:    false,
			DenialCode: ErrCodeProjectDeleteForbidden,
			Reason:     "authority lookup failed under lock",
			HTTPStatus: 500,
		}
	}

	for _, b := range bindings {
		if b.ScopeType != store.RoleScopeProject || b.ScopeID != req.ProjectID {
			continue
		}
		if !isBindingActive(b, now) {
			continue
		}
		rd, rdErr := tx.GetRoleDefinition(ctx, b.RoleDefinitionID)
		if rdErr != nil {
			continue
		}
		if builtInRoleName(rd) == store.ProjectRoleOwner {
			return ProjectDeleteDecision{Allowed: true}
		}
	}

	return ProjectDeleteDecision{
		Allowed:    false,
		DenialCode: ErrCodeProjectDeleteForbidden,
		Reason:     "actor is not a direct project owner (re-evaluated under lock)",
		HTTPStatus: 403,
	}
}

// checkActorStatus verifies the actor is not suspended.
func (svc *ProjectDeletionService) checkActorStatus(ctx context.Context, actorID string) *ProjectDeleteDecision {
	user, err := svc.store.GetUser(ctx, actorID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return &ProjectDeleteDecision{
				Allowed:    false,
				DenialCode: ErrCodeProjectDeleteForbidden,
				Reason:     "actor user not found",
				HTTPStatus: 403,
			}
		}
		return &ProjectDeleteDecision{
			Allowed:    false,
			DenialCode: ErrCodeProjectDeleteForbidden,
			Reason:     "failed to check actor status",
			HTTPStatus: 500,
		}
	}
	if user.Status == "suspended" {
		return &ProjectDeleteDecision{
			Allowed:    false,
			DenialCode: ErrCodeUserSuspended,
			Reason:     "suspended users cannot delete projects",
			HTTPStatus: 403,
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Transactional cascades
// ---------------------------------------------------------------------------

// cascadeSecurityState removes all security-relevant project-scoped state
// within the transaction. This ensures no orphaned authority, credentials,
// or security state survives project deletion. Returns a summary of what
// was cascade-deleted for audit purposes.
func (svc *ProjectDeletionService) cascadeSecurityState(ctx context.Context, tx store.Store, projectID string) (CascadeSummary, error) {
	var cs CascadeSummary

	// 1. Role bindings — all project-scoped authority grants.
	if n, err := tx.DeleteRoleBindingsForScope(ctx, store.RoleScopeProject, projectID); err != nil {
		return cs, fmt.Errorf("cascade role bindings: %w", err)
	} else {
		cs.RoleBindings = n
		if n > 0 {
			svc.logger.Info("cascade-deleted project role bindings", "project_id", projectID, "count", n)
		}
	}

	// 1b. Project visitor rules — each rule, with the bindings it created
	// and its exclusions. The rule rows have no foreign key to the project;
	// a rule left behind would bind matching visitors at the deleted
	// project's ID again on their next request. Bindings are deleted here
	// before the rules are locked, while removing or changing one rule
	// locks the rule before its bindings; both take the project row lock
	// first (Delete step 6, purgeFixtureProject), so they do not run
	// interleaved.
	if n, err := tx.DeleteProjectVisitorRulesByProject(ctx, projectID); err != nil {
		return cs, fmt.Errorf("cascade project visitor rules: %w", err)
	} else {
		cs.ProjectVisitorRules = n
	}

	// 2. Groups — project-scoped groups (which may carry role bindings).
	// Paginate to ensure completeness for projects with many groups.
	for {
		groups, err := tx.ListGroups(ctx, store.GroupFilter{ProjectID: projectID}, store.ListOptions{Limit: 100})
		if err != nil {
			return cs, fmt.Errorf("list project groups: %w", err)
		}
		if len(groups.Items) == 0 {
			break
		}
		for _, g := range groups.Items {
			if err := tx.DeleteGroup(ctx, g.ID); err != nil {
				return cs, fmt.Errorf("cascade group %s: %w", g.ID, err)
			}
			cs.Groups++
		}
	}

	// 3. Secrets — project-scoped secrets (all types, including internal such as
	// SCION_GIT_SSH_KEY). List key names first so the caller can perform
	// best-effort post-commit external backend cleanup (e.g. GCP Secret Manager)
	// after the transaction commits.
	if projSecRows, err := tx.ListSecrets(ctx, store.SecretFilter{Scope: store.ScopeProject, ScopeID: projectID}); err != nil {
		return cs, fmt.Errorf("list project secrets for cleanup: %w", err)
	} else if len(projSecRows) > 0 {
		keys := make([]string, 0, len(projSecRows))
		for _, r := range projSecRows {
			keys = append(keys, r.Key)
		}
		cs.projectSecretKeys = keys
	}
	if n, err := tx.DeleteSecretsByScope(ctx, store.ScopeProject, projectID); err != nil {
		return cs, fmt.Errorf("cascade secrets: %w", err)
	} else {
		cs.Secrets = n
	}

	// 3b. Pending secrets written by the project's agents. They are
	// user-scope secrets awaiting their owners' decision; the project is
	// their provenance, and a pending secret from a deleted project is
	// not offered for approval. Their held values are released by the
	// caller after the commit (ProjectDeleteResult.PendingSecretValueRefs).
	if refs, err := tx.DeletePendingSecretsByProject(ctx, projectID); err != nil {
		return cs, fmt.Errorf("cascade pending secrets: %w", err)
	} else {
		cs.PendingSecrets = len(refs)
		cs.pendingSecretValueRefs = refs
	}

	// 3c. Agent-scoped secrets of every agent in the project (soft-deleted
	// included). CompositeStore.DeleteProject removes the agent rows directly
	// without invoking hardDeleteAgentTx, so we delete their agent-scope
	// secret rows in the transaction here and return their keys for
	// best-effort post-commit external backend cleanup (ptone/scion#8743).
	if n, agentKeys, err := deleteProjectAgentSecretsTx(ctx, tx, projectID); err != nil {
		return cs, fmt.Errorf("cascade agent secrets: %w", err)
	} else {
		cs.Secrets += n
		cs.agentSecretKeys = agentKeys
	}

	// 4. Env vars — project-scoped environment variables.
	if n, err := tx.DeleteEnvVarsByScope(ctx, store.ScopeProject, projectID); err != nil {
		return cs, fmt.Errorf("cascade env vars: %w", err)
	} else {
		cs.EnvVars = n
	}

	// 5. Skill injections — project-scoped skill injections.
	if n, err := tx.DeleteSkillInjectionsByScope(ctx, store.SkillInjectionScopeProject, projectID); err != nil {
		return cs, fmt.Errorf("cascade skill injections: %w", err)
	} else {
		cs.SkillInjections = n
	}

	// 6. GCP service account registrations — project-scoped.
	if sas, err := tx.ListGCPServiceAccounts(ctx, store.GCPServiceAccountFilter{
		Scope:   store.ScopeProject,
		ScopeID: projectID,
	}); err == nil {
		for _, sa := range sas {
			if err := tx.DeleteGCPServiceAccount(ctx, sa.ID); err != nil {
				return cs, fmt.Errorf("cascade GCP SA %s: %w", sa.ID, err)
			}
			cs.GCPServiceAccts++
		}
	} else {
		return cs, fmt.Errorf("list project GCP SAs: %w", err)
	}

	// 7. Templates — project-scoped (DB records only; storage files are external).
	if n, err := tx.DeleteTemplatesByScope(ctx, store.ScopeProject, projectID); err != nil {
		return cs, fmt.Errorf("cascade templates: %w", err)
	} else {
		cs.Templates = n
	}

	// 8. Harness configs — project-scoped (DB records only; storage files are external).
	if n, err := tx.DeleteHarnessConfigsByScope(ctx, store.ScopeProject, projectID); err != nil {
		return cs, fmt.Errorf("cascade harness configs: %w", err)
	} else {
		cs.HarnessConfigs = n
	}

	// 9. User access tokens — project-scoped UATs (security-relevant: live credentials).
	// ValidateToken does NOT check project existence, so orphaned tokens would
	// remain usable for API calls until expiry. Must delete transactionally.
	if n, err := tx.DeleteUserAccessTokensByProject(ctx, projectID); err != nil {
		return cs, fmt.Errorf("cascade UATs: %w", err)
	} else {
		cs.UserAccessTokens = n
	}

	// 10. Schedules and scheduled events — project-scoped jobs.
	// No FK cascade exists; orphaned schedules could continue firing.
	// Runtime dispatch handler checks project existence (partial fail-closed),
	// but transactional deletion is the authoritative cleanup.
	if n, err := tx.DeleteSchedulesByProject(ctx, projectID); err != nil {
		return cs, fmt.Errorf("cascade schedules: %w", err)
	} else {
		cs.Schedules = n
	}

	// 10b. Triggers, webhook endpoints, trigger events/fires, and hub-scoped
	// webhook endpoint internal secrets for the project (ptone/scion#8028).
	if n, err := tx.DeleteTriggersByProject(ctx, projectID); err != nil {
		return cs, fmt.Errorf("cascade triggers: %w", err)
	} else {
		cs.Triggers = n
	}

	// 11. Agent credentials — project-scoped agent auth tokens.
	// No FK from credentials to agents. Parent agent records are deleted by
	// CompositeStore.DeleteProject (Delete step 10), but credential rows
	// would survive as orphans. Delete transactionally before agent deletion.
	if n, err := tx.DeleteAgentCredentialsByProject(ctx, projectID); err != nil {
		return cs, fmt.Errorf("cascade agent credentials: %w", err)
	} else {
		cs.AgentCredentials = n
	}

	// 12. Lifecycle hooks — project-scoped hooks capable of triggering execution.
	// No FK to project; uses scope_type="project" + scope_id=projectID.
	if n, err := tx.DeleteLifecycleHooksByScope(ctx, "project", projectID); err != nil {
		return cs, fmt.Errorf("cascade lifecycle hooks: %w", err)
	} else {
		cs.LifecycleHooks = n
	}

	// 13. Pre-start hooks — project-scoped execution scripts.
	if n, err := tx.DeletePreStartHooksByProject(ctx, projectID); err != nil {
		return cs, fmt.Errorf("cascade pre-start hooks: %w", err)
	} else {
		cs.PreStartHooks = n
	}

	// 14. Project providers — project ↔ broker relationships.
	// No FK cascade; plain join table.
	if n, err := tx.DeleteProjectProvidersByProject(ctx, projectID); err != nil {
		return cs, fmt.Errorf("cascade project providers: %w", err)
	} else {
		cs.ProjectProviders = n
	}

	// 15. Project sync state — workspace sync metadata.
	// No FK cascade; plain data table.
	if n, err := tx.DeleteProjectSyncStatesByProject(ctx, projectID); err != nil {
		return cs, fmt.Errorf("cascade project sync states: %w", err)
	} else {
		cs.ProjectSyncStates = n
	}

	// 16. Delegation edges — every active edge where an agent of the project
	// (soft-deleted ones included) is the delegate or the delegator. The edge
	// rows have no foreign key to the agent and survive the agent delete in
	// CompositeStore.DeleteProject, so they are deactivated here, as a hard
	// delete of each agent would, under one operation ID. The audit summary
	// records that ID so each edge can be traced to this delete.
	if n, opID, err := deactivateProjectAgentEdges(ctx, tx, projectID, svc.nowFunc()); err != nil {
		return cs, err
	} else {
		cs.DelegationEdges = n
		if n > 0 {
			cs.DelegationEdgeOpID = opID
		}
	}

	// 16b. Agent delegation grants — every unrevoked grant bound to an
	// agent of the project (soft-deleted ones included) and the
	// credentials exchanged from it. The project delete runs no agent
	// lifecycle hooks, and grant rows have no foreign key to the agent, so
	// they are revoked here, each with its own revocation audit
	// (.design/agent-delegation.md §16.3).
	if n, err := revokeProjectAgentDelegationGrantsTx(ctx, tx, projectID, auditActorFromContext(ctx), svc.nowFunc().UTC()); err != nil {
		return cs, err
	} else {
		cs.AgentDelegationGrants = n
	}

	// ---------------------------------------------------------------------------
	// Cascade inventory disposition — complete project-linked table audit
	//
	// | Table                  | Mechanism                                              | Security |
	// |------------------------|---------------------------------------------------------|----------|
	// | role_bindings          | Transactional: DeleteRoleBindingsForScope (step 1)      | Auth     |
	// | project_visitor_rules  | Transactional: DeleteProjectVisitorRulesByProject (1b)   | Auth     |
	// |   (+ project_visitor_exclusions and the rules' role_bindings)                       |          |
	// | groups                 | Transactional: ListGroups + DeleteGroup (step 2)         | Auth     |
	// | secrets                | Transactional: DeleteSecretsByScope (step 3)             | Cred     |
	// | pending_secrets        | Transactional: DeletePendingSecretsByProject (step 3b)   | Cred     |
	// | env_vars               | Transactional: DeleteEnvVarsByScope (step 4)             | Config   |
	// | skill_injections       | Transactional: DeleteSkillInjectionsByScope (step 5)     | Config   |
	// | gcp_service_accounts   | Transactional: List + DeleteGCPServiceAccount (step 6)   | Cred     |
	// | templates              | Transactional: DeleteTemplatesByScope (step 7)           | Config   |
	// | harness_configs        | Transactional: DeleteHarnessConfigsByScope (step 8)      | Config   |
	// | user_access_tokens     | Transactional: DeleteUserAccessTokensByProject (step 9)  | Cred     |
	// | schedules (+events)    | Transactional: DeleteSchedulesByProject (step 10)        | Job      |
	// | triggers (+endpoints,  | Transactional: DeleteTriggersByProject (step 10b)        | Job/Cred |
	// |   events, fires, internal webhook secrets)                                        |          |
	// | agent_credentials      | Transactional: DeleteAgentCredentialsByProject (step 11) | Cred     |
	// | lifecycle_hooks        | Transactional: DeleteLifecycleHooksByScope (step 12)     | Job      |
	// | pre_start_hooks        | Transactional: DeletePreStartHooksByProject (step 13)    | Job      |
	// | project_providers      | Transactional: DeleteProjectProvidersByProject (step 14) | Data     |
	// |   (DB: project_contributors — store layer uses "provider" vocabulary)              |          |
	// | project_sync_state     | Transactional: DeleteProjectSyncStatesByProject (step 15)| Data     |
	// | delegation_edges       | Transactional: deactivated, rows kept (step 16)          | Auth     |
	// | agent_delegation_grants| Transactional: revoked, rows kept (step 16b)             | Auth     |
	// |   (+ agent_delegated_credentials, revoked with each grant)                          |          |
	// | agents                 | Explicit code in CompositeStore.DeleteProject (step 17)  | Runtime  |
	// | notifications          | Explicit code in CompositeStore.DeleteProject            | Data     |
	// | notification_subs      | Explicit code in CompositeStore.DeleteProject            | Data     |
	// | conversations          | Retained — historical audit/chat data; no auth grants    | None     |
	// | messages               | Retained — historical audit/chat data; no auth grants    | None     |
	// | broker_dispatches      | Retained — historical dispatch log; no security role     | None     |
	// | subscription_templates | Retained — nullable project_id; not exclusively scoped   | None     |
	// ---------------------------------------------------------------------------

	return cs, nil
}

// deleteProjectAgentSecretsTx deletes agent-scoped secret rows for every
// agent (soft-deleted or live) belonging to projectID inside tx, returning
// the total rows deleted and a map of agentID -> secret key names for
// best-effort post-commit external backend cleanup.
func deleteProjectAgentSecretsTx(ctx context.Context, tx store.Store, projectID string) (int, map[string][]string, error) {
	total := 0
	var agentKeys map[string][]string
	cursor := ""
	for {
		page, err := tx.ListAgents(ctx, store.AgentFilter{ProjectID: projectID, IncludeDeleted: true},
			store.ListOptions{Limit: 100, Cursor: cursor, SkipTotalCount: true})
		if err != nil {
			return total, agentKeys, fmt.Errorf("list project agents for secret cleanup: %w", err)
		}
		if page == nil {
			return total, agentKeys, fmt.Errorf("%w: nil agent page in deleteProjectAgentSecretsTx", store.ErrInvalidInput)
		}
		for _, a := range page.Items {
			rows, err := tx.ListSecrets(ctx, store.SecretFilter{Scope: store.ScopeAgent, ScopeID: a.ID})
			if err != nil {
				return total, agentKeys, fmt.Errorf("list agent secrets for agent %s: %w", a.ID, err)
			}
			if len(rows) == 0 {
				continue
			}
			keys := make([]string, 0, len(rows))
			for _, r := range rows {
				keys = append(keys, r.Key)
			}
			if agentKeys == nil {
				agentKeys = make(map[string][]string)
			}
			agentKeys[a.ID] = keys
			n, err := tx.DeleteSecretsByScope(ctx, store.ScopeAgent, a.ID)
			if err != nil {
				return total, agentKeys, fmt.Errorf("delete agent secrets for agent %s: %w", a.ID, err)
			}
			total += n
		}
		if page.NextCursor == "" {
			return total, agentKeys, nil
		}
		cursor = page.NextCursor
	}
}

// deactivateProjectAgentEdges deactivates every active delegation edge where
// an agent of projectID, soft-deleted or not, is the delegate or the
// delegator, with cause agent_hard_delete under one operation ID. It returns
// the number of edges deactivated and the operation ID.
func deactivateProjectAgentEdges(ctx context.Context, tx store.Store, projectID string, now time.Time) (int, string, error) {
	d := store.Deactivation{Cause: store.EdgeDeactivationAgentHardDelete, At: &now, OpID: api.NewUUID()}
	total := 0
	cursor := ""
	for {
		page, err := tx.ListAgents(ctx, store.AgentFilter{ProjectID: projectID, IncludeDeleted: true},
			store.ListOptions{Limit: 100, Cursor: cursor, SkipTotalCount: true})
		if err != nil {
			return total, d.OpID, fmt.Errorf("list project agents for edge deactivation: %w", err)
		}
		if page == nil {
			// Items holds values, so a page is the only nil the walk can
			// meet. Fail rather than treat it as empty and leave edges active.
			return total, d.OpID, fmt.Errorf("%w: nil agent page in deactivateProjectAgentEdges", store.ErrInvalidInput)
		}
		for _, a := range page.Items {
			n, err := tx.DeactivateDelegationEdgesForDelegate(ctx, store.DelegationPrincipalAgent, a.ID, d)
			if err != nil {
				return total, d.OpID, fmt.Errorf("deactivate edges delegated to agent %s: %w", a.ID, err)
			}
			total += n
			n, err = tx.DeactivateDelegationEdgesForDelegator(ctx, store.DelegationPrincipalAgent, a.ID, d)
			if err != nil {
				return total, d.OpID, fmt.Errorf("deactivate edges delegated by agent %s: %w", a.ID, err)
			}
			total += n
			// The agent's service-account assignment ends with it, under
			// the same operation ID. It is not counted as an edge.
			if _, err := tx.DeactivateAgentServiceAccountAssignments(ctx, a.ID, d); err != nil {
				return total, d.OpID, fmt.Errorf("deactivate service-account assignments of agent %s: %w", a.ID, err)
			}
		}
		if page.NextCursor == "" {
			return total, d.OpID, nil
		}
		cursor = page.NextCursor
	}
}

// ---------------------------------------------------------------------------
// Audit
// ---------------------------------------------------------------------------

// createAuditRecord writes a mutation audit record within the transaction.
func (svc *ProjectDeletionService) createAuditRecord(ctx context.Context, txStore store.Store, record *store.MutationAuditRecord) error {
	// E.2a: consolidated actor/credential-snapshot/correlation helper (plan
	// §3.3), replacing this function's own copy of the extraction logic.
	// ApplyActor only fills fields the caller has not already set explicitly.
	auditActorFromContext(ctx).ApplyActor(record)
	if record.Timestamp.IsZero() {
		record.Timestamp = svc.nowFunc()
	}
	return txStore.CreateMutationAudit(ctx, record)
}

// marshalDeletionAuditJSON marshals a map to JSON for audit before/after fields.
func marshalDeletionAuditJSON(m map[string]string) string {
	b, err := json.Marshal(m)
	if err != nil {
		return "{}"
	}
	return string(b)
}
