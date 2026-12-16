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

package authzop

// agentOperations lists the catalog operations for agent lifecycle, read, update and special operations.
var agentOperations = []OperationSpec{
	// =====================================================================
	// Domain: agent — agent lifecycle
	// =====================================================================
	{
		ID:          "agent.lifecycle.create",
		Domain:      "agent",
		Description: "Create an agent in a project",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents", Method: "POST", Response: ResponseCredential},
			// The project form takes the project from the path; both forms
			// authorize agent.create on that project (authorizeAgentCreate).
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/projects/{projectId}/agents", Method: "POST", Response: ResponseCredential},
		},
		Principals:       []PrincipalKind{PrincipalUser, PrincipalAgent},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialScopedUAT, CredentialAgentJWT},
		ResourceResolver: "project-from-body",
		BasePermission:   "agent.create",
		Effects:          []SecurityEffect{EffectCreateResource, EffectGrantAuthority},
		DelegationKind:   DelegationNonAmplification,
		DelegationDescription: "Actor must hold the role and scopes delegated to the new agent (CanDelegate non-amplification); " +
			"an agent actor is also evaluated against the delegation ceiling of its live delegation chain for agent.create on the target project",
		AuthorityEval: AuthorityEvalNone,
		// commitAgentCreate writes the agent row, its delegation edge and
		// this record in one transaction.
		AuditObligation: &AuditObligation{
			EventType:     "agent_delegation",
			ContextFields: []string{"actor_id"},
			AfterFields:   []string{"agent_id", "can_delegate_result"},
			Atomic:        true,
		},
		// conflict: the user or agent the agent belongs to no longer exists
		// (deleted while the create ran), or its slug's identity key is taken.
		DenialCodes: []DenialCode{DenialForbidden, DenialConflict},
		TestRefs: []TestRef{
			{Package: "pkg/hub/authzop", Function: "TestCatalogValidation"},
			{Package: "pkg/hub", Function: "TestAgentCreate_ExplicitRoleAboveParentDenied"},
			{Package: "pkg/hub", Function: "TestAgentCreate_RequiresLiveDelegator"},
			{Package: "pkg/hub", Function: "TestCreateAuditFailureRollsBack"},
		},
		Bearer: AdmitOn(BearerTargetProjectBody, BearerBoundaryProject, BearerBoundaryHub),
	},
	{
		ID:          "agent.lifecycle.delete",
		Domain:      "agent",
		Description: "Delete an agent; force=true while trajectory capture custody hold applies (or on a held agent) additionally requires project.trajectory.force_delete on the project (403 capture_force_delete_forbidden) and records audit + capture-gap harvest rows",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}", Method: "DELETE"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/projects/{projectId}/agents/{id}", Method: "DELETE"},
		},
		Principals:       []PrincipalKind{PrincipalUser, PrincipalAgent},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialScopedUAT, CredentialAgentJWT},
		ResourceResolver: "agent-from-url",
		BasePermission:   "agent.delete",
		Effects:          []SecurityEffect{EffectDeleteResource},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		AuditObligation: &AuditObligation{
			EventType:     "agent.lifecycle.delete",
			ContextFields: []string{"actor_id", "project_id"},
			BeforeFields:  []string{"agent_id", "agent_name"},
			Atomic:        true,
		},
		DenialCodes: []DenialCode{DenialForbidden},
		TestRefs:    []TestRef{{Package: "pkg/hub/authzop", Function: "TestCatalogValidation"}},
		Bearer:      AdmitOn(BearerTargetAgentRecord, BearerBoundaryProject, BearerBoundaryHub),
	},

	// Agent actions on the by-id and project alias forms. Every entry point
	// resolves through ResolveAgentSubRoute (pkg/hub/agent_routes.go);
	// TestAgentSubRoute_CatalogDrift checks these against that table.
	{
		ID:          "agent.lifecycle.control",
		Domain:      "agent",
		Description: "Start, stop, suspend, snapshot-tag, revert, or restart an agent; suspending a never-suspend agent requires force=true from a human principal (agent principals are refused with 403 force_suspend_forbidden); snapshot-tag and revert are gated by hub.substrate_snapshots and snapshot-tag with published=true additionally requires hub.config.update from a human principal",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/start", Method: "POST"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/stop", Method: "POST"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/suspend", Method: "POST"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/snapshot-tag", Method: "POST"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/revert", Method: "POST"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/restart", Method: "POST"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/projects/{projectId}/agents/{id}/start", Method: "POST"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/projects/{projectId}/agents/{id}/stop", Method: "POST"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/projects/{projectId}/agents/{id}/suspend", Method: "POST"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/projects/{projectId}/agents/{id}/snapshot-tag", Method: "POST"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/projects/{projectId}/agents/{id}/revert", Method: "POST"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/projects/{projectId}/agents/{id}/restart", Method: "POST"},
		},
		Principals:       []PrincipalKind{PrincipalUser, PrincipalAgent},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialScopedUAT, CredentialAgentJWT},
		ResourceResolver: "agent-from-url",
		BasePermission:   "agent.lifecycle",
		Effects:          []SecurityEffect{EffectUpdateResource},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		// Forced manual suspend of a never-suspend agent emits agent.suspend.forced
		// via emitMutationAudit after the broker stop and suspended status write.
		AuditObligation: &AuditObligation{
			EventType:              "agent.suspend.forced",
			ContextFields:          []string{"actor_id", "agent_id"},
			BeforeFields:           []string{"phase", "activity", "suspend_policy"},
			AfterFields:            []string{"phase", "suspend_reason"},
			Atomic:                 false,
			NonAtomicJustification: "Forced suspend dispatches the container stop to the runtime broker before recording phase=suspended; the agent.suspend.forced audit record is emitted via emitMutationAudit immediately after the status write commits",
		},
		// forbidden: missing agent.lifecycle, or force=true from an agent principal
		// (403 force_suspend_forbidden). conflict: suspending a never-suspend agent
		// without force=true (409 agent_never_suspend).
		DenialCodes: []DenialCode{DenialForbidden, DenialConflict},
		TestRefs:    []TestRef{{Package: "pkg/hub", Function: "TestAgentSubRoute_CatalogDrift"}},
		Bearer:      AdmitOn(BearerTargetAgentRecord, BearerBoundaryProject, BearerBoundaryHub),
	},
	{
		ID:          "agent.lifecycle.restore",
		Domain:      "agent",
		Description: "Restore a soft-deleted agent",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/restore", Method: "POST"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/projects/{projectId}/agents/{id}/restore", Method: "POST"},
		},
		Principals:       []PrincipalKind{PrincipalUser, PrincipalAgent},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialScopedUAT, CredentialAgentJWT},
		ResourceResolver: "agent-from-url",
		BasePermission:   "agent.lifecycle",
		Effects:          []SecurityEffect{EffectUpdateResource},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		// conflict: the user or agent the agent belongs to no longer exists, its
		// identity key is now taken by another agent, a delegator of its
		// restored edges is not live, or one of those edges conflicts.
		DenialCodes: []DenialCode{DenialForbidden, DenialConflict},
		TestRefs:    []TestRef{{Package: "pkg/hub", Function: "TestAgentSubRoute_CatalogDrift"}},
		Bearer:      AdmitOn(BearerTargetAgentRecord, BearerBoundaryProject, BearerBoundaryHub),
	},
	{
		ID:          "agent.lifecycle.exec",
		Domain:      "agent",
		Description: "Run a command in an agent's container",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/exec", Method: "POST"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/projects/{projectId}/agents/{id}/exec", Method: "POST"},
		},
		Principals:       []PrincipalKind{PrincipalUser, PrincipalAgent},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialScopedUAT, CredentialAgentJWT},
		ResourceResolver: "agent-from-url",
		BasePermission:   "agent.attach",
		Effects:          []SecurityEffect{EffectUpdateResource},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden},
		TestRefs:         []TestRef{{Package: "pkg/hub", Function: "TestAgentSubRoute_CatalogDrift"}},
		Bearer:           AdmitOn(BearerTargetAgentRecord, BearerBoundaryProject, BearerBoundaryHub),
	},
	{
		ID:          "agent.screen.read",
		Domain:      "agent",
		Description: "Read the terminal screen saved before an agent's most recent suspend",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/screen", Method: "GET"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/projects/{projectId}/agents/{id}/screen", Method: "GET"},
		},
		Principals:       []PrincipalKind{PrincipalUser, PrincipalAgent},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialScopedUAT, CredentialAgentJWT},
		ResourceResolver: "agent-from-url",
		BasePermission:   "agent.attach",
		Effects:          []SecurityEffect{EffectReadOne},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden},
		TestRefs:         []TestRef{{Package: "pkg/hub", Function: "TestAgentSubRoute_CatalogDrift"}},
		Bearer:           AdmitOn(BearerTargetAgentRecord, BearerBoundaryProject, BearerBoundaryHub),
	},
	{
		ID:          "agent.lifecycle.env",
		Domain:      "agent",
		Description: "Submit environment values to an agent",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/env", Method: "POST", Response: ResponseCallerSpecific},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/projects/{projectId}/agents/{id}/env", Method: "POST", Response: ResponseCallerSpecific},
		},
		Principals:       []PrincipalKind{PrincipalUser, PrincipalAgent},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialScopedUAT, CredentialAgentJWT},
		ResourceResolver: "agent-from-url",
		BasePermission:   "agent.attach",
		Effects:          []SecurityEffect{EffectUpdateResource},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden},
		TestRefs:         []TestRef{{Package: "pkg/hub", Function: "TestAgentSubRoute_CatalogDrift"}},
		Bearer:           AdmitOn(BearerTargetAgentRecord, BearerBoundaryProject, BearerBoundaryHub),
	},
	{
		ID:          "agent.lifecycle.resetauth",
		Domain:      "agent",
		Description: "Reset an agent's harness authentication",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/reset-auth", Method: "POST"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/projects/{projectId}/agents/{id}/reset-auth", Method: "POST"},
		},
		Principals:       []PrincipalKind{PrincipalUser, PrincipalAgent},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialScopedUAT, CredentialAgentJWT},
		ResourceResolver: "agent-from-url",
		BasePermission:   "agent.attach",
		Effects:          []SecurityEffect{EffectUpdateResource},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden},
		TestRefs:         []TestRef{{Package: "pkg/hub", Function: "TestAgentSubRoute_CatalogDrift"}},
		Bearer:           AdmitOn(BearerTargetAgentRecord, BearerBoundaryProject, BearerBoundaryHub),
	},
	{
		ID:          "agent.hold.lift",
		Domain:      "agent",
		Description: "Lift the holds of a suspended agent whose owners are admitted to its project again (hub admin)",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/hold/lift", Method: "POST"},
		},
		Principals:       []PrincipalKind{PrincipalUser},
		Credentials:      []CredentialKind{CredentialSessionJWT},
		ResourceResolver: "agent-from-url",
		BasePermission:   "agent.update",
		Effects:          []SecurityEffect{EffectUpdateResource},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden},
		TestRefs:         []TestRef{{Package: "pkg/hub", Function: "TestAgentSubRoute_CatalogDrift"}, {Package: "pkg/hub", Function: "TestAgentHoldLift"}},
		Bearer:           SessionOnly(ReasonGovernancePending),
	},
	{
		ID:          "agent.mounts.acknowledge",
		Domain:      "agent",
		Description: "Run a live bind-mount check and acknowledge a missing host bind source hold on a running legacy container (hub admin)",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/acknowledge-mounts", Method: "POST"},
		},
		Principals:       []PrincipalKind{PrincipalUser},
		Credentials:      []CredentialKind{CredentialSessionJWT},
		ResourceResolver: "agent-from-url",
		BasePermission:   "agent.update",
		Effects:          []SecurityEffect{EffectUpdateResource},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden},
		TestRefs:         []TestRef{{Package: "pkg/hub", Function: "TestAgentSubRoute_CatalogDrift"}, {Package: "pkg/hub", Function: "TestAgentAcknowledgeMounts"}},
		Bearer:           SessionOnly(ReasonGovernancePending),
	},
	{
		ID:          "agent.lifecycle.reincarnate",
		Domain:      "agent",
		Description: "Reincarnate an agent. Patch flags also require agent.update for user callers, and --image or --harness requires agent.attach for all callers",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/reincarnate", Method: "POST"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/projects/{projectId}/agents/{id}/reincarnate", Method: "POST"},
		},
		Principals:       []PrincipalKind{PrincipalUser, PrincipalAgent},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialScopedUAT, CredentialAgentJWT},
		ResourceResolver: "agent-from-url",
		BasePermission:   "agent.lifecycle",
		Effects:          []SecurityEffect{EffectUpdateResource},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden},
		TestRefs: []TestRef{
			{Package: "pkg/hub", Function: "TestAgentSubRoute_CatalogDrift"},
			{Package: "pkg/hub", Function: "TestReincarnateAgent_ImageEditRequiresAttach"},
			{Package: "pkg/hub", Function: "TestReincarnateAgent_HarnessSwitchRequiresAttach"},
		},
		Bearer: AdmitOn(BearerTargetAgentRecord, BearerBoundaryProject, BearerBoundaryHub),
	},

	// =====================================================================
	// Domain: agent — agent read, update, and special operations
	// =====================================================================
	{
		ID:          "agent.read",
		Domain:      "agent",
		Description: "Read a single agent's metadata by ID",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}", Method: "GET", Response: ResponseCallerSpecific},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/projects/{projectId}/agents/{id}", Method: "GET", Response: ResponseCallerSpecific},
		},
		// An agent delegated credential is admitted here behind
		// hub.agent_delegation (agentDelegationAdmittedRoutes in pkg/hub).
		Principals:       []PrincipalKind{PrincipalUser, PrincipalAgent, PrincipalAgentDelegated},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialScopedUAT, CredentialAgentJWT, CredentialDelegatedAgent},
		ResourceResolver: "agent-from-url",
		BasePermission:   "agent.read",
		Effects:          []SecurityEffect{EffectReadOne},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden},
		TestRefs:         []TestRef{{Package: "pkg/hub/authzop", Function: "TestCatalogValidation"}},
		Bearer:           AdmitOn(BearerTargetAgentRecord, BearerBoundaryProject, BearerBoundaryHub),
	},
	// RS2: agent.list — split from agent.read because the list operation
	// has distinct authorization semantics: scope-based resolution with
	// store-pushed intersection, Mine/Shared classification via project
	// ownership (not agent creator), slug oracle prevention, and cursor
	// binding that includes the authorization context.
	{
		ID:          "agent.list",
		Domain:      "agent",
		Description: "List agents within the caller's authorized project scope. A user access token needs agent:list on either boundary: a project token lists only its boundary project's agents. The project form lists one project's agents and decides agent.list on that project. An agent delegated credential is admitted on the hub and project forms: its scope is the authorizing user's list scope within the grant boundary (on the project form, within that one project), and each item is also decided for agent.read",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents", Method: "GET"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/projects/{id}/agents", Method: "GET"},
		},
		Principals:       []PrincipalKind{PrincipalUser, PrincipalAgent, PrincipalAgentDelegated},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialScopedUAT, CredentialAgentJWT, CredentialDelegatedAgent},
		ResourceResolver: "list-scope-resolver",
		BasePermission:   "agent.list",
		Effects:          []SecurityEffect{EffectListScoped},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		Invariants: []Invariant{
			{ID: "scope-pushed-query", Description: "Rows, totalCount, and nextCursor come from the same SQL predicate that includes the authorization scope", Kind: InvariantSecurity, FailClosed: true},
			{ID: "cursor-scope-binding", Description: "Cursor binding includes endpoint, caller filters, authorization scope, and principal/credential context", Kind: InvariantSecurity, FailClosed: true},
			{ID: "no-broad-query-on-none", Description: "ScopeSetNone produces empty list without issuing any resource query", Kind: InvariantSecurity, FailClosed: true},
			{ID: "slug-not-oracle", Description: "Project slug lookup for agent list filter must not distinguish unauthorized from nonexistent", Kind: InvariantSecurity, FailClosed: true},
		},
		DenialCodes: []DenialCode{DenialForbidden, DenialCredentialInsufficient, DenialUserSuspended, "credential_not_admitted", "delegated_list_sort_unsupported"},
		TestRefs: []TestRef{
			{Package: "pkg/hub", Function: "TestRS2_AgentListScopePushed"},
			{Package: "pkg/hub", Function: "TestRS2_AgentListMineSharedClassification"},
			{Package: "pkg/hub", Function: "TestRS2_AgentListSlugOracle"},
			{Package: "pkg/hub", Function: "TestRS2_AgentListMultiPageInterleaved"},
			{Package: "pkg/hub", Function: "TestRS2_FailureInjection_PrincipalGroupClosure"},
			{Package: "pkg/hub", Function: "TestRS2_FailureInjection_StoreListCount"},
			{Package: "pkg/hub", Function: "TestRS2_CursorReplayAfterGrantRemoval"},
			{Package: "pkg/hub", Function: "TestRS2_CursorReplayAfterBindingExpiry"},
			{Package: "pkg/hub", Function: "TestRS2_AllPlusConstraint_EndToEnd"},
			{Package: "pkg/hub", Function: "TestRS2_ProductionAgentJWT"},
			{Package: "pkg/hub", Function: "TestRS2_SystemAllSharedSemantics"},
			{Package: "pkg/hub", Function: "TestRS2_GroupChangeCursorReplay"},
			{Package: "pkg/hub", Function: "TestRS2_ConstraintChangeCursorReplay"},
			{Package: "pkg/hub", Function: "TestRS2_TransitiveGroupAccess"},
			{Package: "pkg/hub", Function: "TestRS2_FilterCompositionMatrix"},
			{Package: "pkg/hub", Function: "TestListCaveats_ProjectBoundaryRequiresListPermissionInCeiling"},
			{Package: "pkg/hub", Function: "TestProjectAgentListToken_RequiresAgentListOnTheProject"},
			{Package: "pkg/hub", Function: "TestListFilters_CannotEnlargeTokenResults"},
			{Package: "pkg/hub", Function: "TestAgentDelegatedAgentList_ExplicitScopeAcrossProjects"},
			{Package: "pkg/hub", Function: "TestAgentDelegatedAgentList_MixedItemsAndCounts"},
			{Package: "pkg/hub", Function: "TestDelegatedProjectAgentList_ScopeAndBinding"},
		},
		Bearer: AdmitOn(BearerTargetListScope, BearerBoundaryProject, BearerBoundaryHub),
	},
	{
		ID:          "agent.update",
		Domain:      "agent",
		Description: "Update agent configuration or metadata. Changing config.env or config.image also requires agent.attach; agent principals are refused label edits; writes agent.suspend_policy.set when suspendPolicy changes and agent.labels.update when labels change",
		EntryPoints: []EntryPoint{
			// handleAgentByID (handlers_agents_core.go) dispatches the
			// no-action, no-sub-resource case on r.Method: PATCH, not PUT.
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}", Method: "PATCH", Response: ResponseCallerSpecific},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/projects/{projectId}/agents/{id}", Method: "PATCH", Response: ResponseCallerSpecific},
		},
		Principals:  []PrincipalKind{PrincipalUser},
		Credentials: []CredentialKind{CredentialSessionJWT, CredentialScopedUAT},
		// applyAgentUpdate also applies, for every caller: agent.attach on
		// config.env and config.image writes (and on held-edit fold in
		// planPendingFold), the passthrough gate (authorizePassthroughIdentity)
		// on a passthrough GCP identity, gcp_service_account.assign on an
		// assigned service account (authorizeSAAssignment), and the
		// stateVersion check.
		ResourceResolver: "agent-from-url",
		BasePermission:   "agent.update",
		Effects:          []SecurityEffect{EffectUpdateResource},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		// Written atomically in the PATCH transaction only when suspendPolicy changes.
		AuditObligation: &AuditObligation{
			EventType:     "agent.suspend_policy.set",
			ContextFields: []string{"actor_id"},
			BeforeFields:  []string{"suspend_policy"},
			AfterFields:   []string{"suspend_policy"},
			Atomic:        true,
		},
		DenialCodes: []DenialCode{DenialForbidden, DenialConflict},
		TestRefs: []TestRef{
			{Package: "pkg/hub/authzop", Function: "TestCatalogValidation"},
			{Package: "pkg/hub", Function: "TestAgentUpdateToken_PassthroughGateStillApplies"},
			{Package: "pkg/hub", Function: "TestAgentUpdateToken_ServiceAccountAssignRequiresAssignSelector"},
			{Package: "pkg/hub", Function: "TestPatchAgent_ImageEditRequiresAttach"},
			{Package: "pkg/hub", Function: "TestPendingReauth_ImageEditRequiresAttach"},
			{Package: "pkg/hub", Function: "TestPatchAgentLabels_PatchMultiFieldAuditAndRollback"},
		},
		Bearer: AdmitOn(BearerTargetAgentRecord, BearerBoundaryProject, BearerBoundaryHub),
	},
	{
		ID:          "agent.labels.update",
		Domain:      "agent",
		Description: "Merge-update an agent's labels (add, change, or remove individual keys without replacing unrelated labels). Admits human callers with agent.update and local agents editing non-reserved keys on their direct children in the same project (never self, orphans, or reserved scion.*/system keys); audits every label change atomically",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/labels", Method: "PATCH", Response: ResponseCallerSpecific},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/projects/{projectId}/agents/{id}/labels", Method: "PATCH", Response: ResponseCallerSpecific},
		},
		Principals:       []PrincipalKind{PrincipalUser, PrincipalAgent},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialScopedUAT, CredentialAgentJWT},
		ResourceResolver: "agent-from-url",
		BasePermission:   "agent.update",
		Effects:          []SecurityEffect{EffectUpdateResource},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		AuditObligation: &AuditObligation{
			EventType:     "agent.labels.update",
			ContextFields: []string{"actor_id"},
			BeforeFields:  []string{"labels"},
			AfterFields:   []string{"labels"},
			Atomic:        true,
		},
		DenialCodes: []DenialCode{DenialForbidden, DenialConflict},
		TestRefs: []TestRef{
			{Package: "pkg/hub", Function: "TestAgentSubRoute_CatalogDrift"},
			{Package: "pkg/hub", Function: "TestPatchAgentLabels_Authorization"},
			{Package: "pkg/hub", Function: "TestPatchAgentLabels_CreatorAgentMatrix"},
			{Package: "pkg/hub", Function: "TestPatchAgentLabels_ReservedKeysAndUnauthenticated"},
			{Package: "pkg/hub", Function: "TestPatchAgentLabels_ConcurrentMerge"},
		},
		Bearer: AdmitOn(BearerTargetAgentRecord, BearerBoundaryProject, BearerBoundaryHub),
	},
	{
		ID:          "agent.update.pendingconfig.delete",
		Domain:      "agent",
		Description: "Discard an agent's pending config edits (behind hub.agent_edit_held; 404 while it is off)",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/pending-config", Method: "DELETE", Response: ResponseCallerSpecific},
		},
		Principals:  []PrincipalKind{PrincipalUser},
		Credentials: []CredentialKind{CredentialSessionJWT, CredentialScopedUAT},
		// discardAgentPendingConfig also applies the optional stateVersion
		// check. Discarding grants nothing: it only removes edits that were
		// never applied.
		ResourceResolver: "agent-from-url",
		BasePermission:   "agent.update",
		Effects:          []SecurityEffect{EffectUpdateResource},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden, DenialConflict},
		TestRefs: []TestRef{
			{Package: "pkg/hub", Function: "TestAgentSubRoute_CatalogDrift"},
			{Package: "pkg/hub", Function: "TestAgentPendingConfig_DiscardClearsAndAudits"},
		},
		Bearer: AdmitOn(BearerTargetAgentRecord, BearerBoundaryProject, BearerBoundaryHub),
	},
	{
		ID:          "agent.status.update",
		Domain:      "agent",
		Description: "Report an agent's status: the agent itself, or a user who may update the agent",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/status", Method: "POST"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/projects/{projectId}/agents/{id}/status", Method: "POST"},
		},
		// updateAgentStatus admits the agent itself for its own record with
		// the agent:status:update scope; every other caller needs
		// agent.update on the agent.
		Principals:       []PrincipalKind{PrincipalUser, PrincipalAgent},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialScopedUAT, CredentialAgentJWT},
		ResourceResolver: "agent-from-url",
		BasePermission:   "agent.update",
		Effects:          []SecurityEffect{EffectUpdateResource},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden},
		TestRefs:         []TestRef{{Package: "pkg/hub", Function: "TestAgentSubRoute_CatalogDrift"}},
		Bearer:           AdmitOn(BearerTargetAgentRecord, BearerBoundaryProject, BearerBoundaryHub),
	},
	{
		ID:          "agent.workspace.read",
		Domain:      "agent",
		Description: "Read an agent's workspace sync status",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/workspace", Method: "GET"},
		},
		Principals:       []PrincipalKind{PrincipalUser},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialScopedUAT},
		ResourceResolver: "agent-from-url",
		BasePermission:   "agent.read",
		Effects:          []SecurityEffect{EffectReadOne},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden},
		TestRefs:         []TestRef{{Package: "pkg/hub", Function: "TestBearerDispositionMatrix_CatalogEntryPoints"}},
		Bearer:           AdmitOn(BearerTargetAgentRecord, BearerBoundaryProject, BearerBoundaryHub),
	},
	{
		ID:          "agent.workspace.sync",
		Domain:      "agent",
		Description: "Sync an agent's workspace from or to the agent",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/workspace/sync-from", Method: "POST", Response: ResponseCredential},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/workspace/sync-to", Method: "POST", Response: ResponseCredential},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/workspace/sync-to/finalize", Method: "POST"},
		},
		Principals:       []PrincipalKind{PrincipalUser},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialScopedUAT},
		ResourceResolver: "agent-from-url",
		BasePermission:   "agent.update",
		Effects:          []SecurityEffect{EffectUpdateResource},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden},
		TestRefs:         []TestRef{{Package: "pkg/hub", Function: "TestBearerDispositionMatrix_CatalogEntryPoints"}},
		Bearer:           AdmitOn(BearerTargetAgentRecord, BearerBoundaryProject, BearerBoundaryHub),
	},
	{
		ID:          "agent.logs.read",
		Domain:      "agent",
		Description: "Read an agent's runtime logs and Cloud Logging entries, and stream its Cloud Logging entries. A stream opened by a token ends once the token stops validating or loses agent.read",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/logs", Method: "GET"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/projects/{projectId}/agents/{id}/logs", Method: "GET"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/cloud-logs", Method: "GET"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/projects/{projectId}/agents/{id}/cloud-logs", Method: "GET"},
			{Kind: EntryPointSSE, Pattern: "/api/v1/agents/{id}/cloud-logs/stream", Method: "GET"},
			{Kind: EntryPointSSE, Pattern: "/api/v1/projects/{projectId}/agents/{id}/cloud-logs/stream", Method: "GET"},
		},
		// An agent caller reads only agents of its own project
		// (checkAgentReadScope and the handlers' project check). The log
		// stream re-checks a user access token on every
		// streamCredentialRecheckInterval and ends once the token stops
		// validating or loses agent.read.
		Principals:       []PrincipalKind{PrincipalUser, PrincipalAgent},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialScopedUAT, CredentialAgentJWT},
		ResourceResolver: "agent-from-url",
		BasePermission:   "agent.read",
		Effects:          []SecurityEffect{EffectReadOne},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden},
		TestRefs:         []TestRef{{Package: "pkg/hub", Function: "TestBearerDispositionMatrix_CatalogEntryPoints"}},
		Bearer:           AdmitOn(BearerTargetAgentRecord, BearerBoundaryProject, BearerBoundaryHub),
	},
	{
		ID:          "agent.messages.read",
		Domain:      "agent",
		Description: "Read and stream an agent's message history and message logs. agent.attach gives the full history; agent.read alone gives the messages the caller sent or received. A stream opened by a token ends once the token stops validating or loses the permission that admitted it",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/messages", Method: "GET"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/message-logs", Method: "GET"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/projects/{projectId}/agents/{id}/message-logs", Method: "GET"},
			{Kind: EntryPointSSE, Pattern: "/api/v1/agents/{id}/messages/stream", Method: "GET"},
			{Kind: EntryPointSSE, Pattern: "/api/v1/agents/{id}/message-logs/stream", Method: "GET"},
			{Kind: EntryPointSSE, Pattern: "/api/v1/projects/{projectId}/agents/{id}/message-logs/stream", Method: "GET"},
		},
		// agent.attach on the agent gives the full history; agent.read alone
		// gives only the messages the caller took part in. The streams apply
		// the same rule for every caller, and a stream opened by a user
		// access token ends once the token stops validating or loses the
		// permission that admitted it.
		Principals:       []PrincipalKind{PrincipalUser, PrincipalAgent},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialScopedUAT, CredentialAgentJWT},
		ResourceResolver: "agent-from-url",
		BasePermission:   "agent.read",
		Effects:          []SecurityEffect{EffectReadOne},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden},
		TestRefs:         []TestRef{{Package: "pkg/hub", Function: "TestBearerDispositionMatrix_CatalogEntryPoints"}},
		Bearer:           AdmitOn(BearerTargetAgentRecord, BearerBoundaryProject, BearerBoundaryHub),
	},
	{
		ID:          "agent.metrics.read",
		Domain:      "agent",
		Description: "Read an agent's aggregate or individual session metrics",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/metrics/summary", Method: "GET"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/metrics/session/{id}", Method: "GET"},
		},
		Principals:       []PrincipalKind{PrincipalUser, PrincipalAgent},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialScopedUAT, CredentialAgentJWT},
		ResourceResolver: "agent-from-url",
		BasePermission:   "agent.read",
		Effects:          []SecurityEffect{EffectReadOne},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden},
		TestRefs:         []TestRef{{Package: "pkg/hub", Function: "TestBearerDispositionMatrix_CatalogEntryPoints"}},
		Bearer:           AdmitOn(BearerTargetAgentRecord, BearerBoundaryProject, BearerBoundaryHub),
	},
	{
		ID:          "agent.lifecycle.keys",
		Domain:      "agent",
		Description: "Send keystrokes to an agent's session",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/keys", Method: "POST"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/projects/{projectId}/agents/{id}/keys", Method: "POST"},
		},
		Principals:       []PrincipalKind{PrincipalUser, PrincipalAgent},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialScopedUAT, CredentialAgentJWT},
		ResourceResolver: "agent-from-url",
		BasePermission:   "agent.attach",
		Effects:          []SecurityEffect{EffectUpdateResource},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden},
		TestRefs:         []TestRef{{Package: "pkg/hub", Function: "TestBearerDispositionMatrix_CatalogEntryPoints"}},
		Bearer:           AdmitOn(BearerTargetAgentRecord, BearerBoundaryProject, BearerBoundaryHub),
	},
	{
		ID:          "agent.action.message",
		Domain:      "agent",
		Description: "Send a message to an agent through its message action. A user's post into a thread by thread key also needs the post action of chat-thread-access on the agent's project (project:read, then project.chat_post; 403 chat_post_denied with reason read_only), decided before any wake or row",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/message", Method: "POST"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/projects/{projectId}/agents/{id}/message", Method: "POST"},
		},
		// authorizeAgentMessage applies the recipient's message mode and,
		// for a user access token, the agent:message selector and the token
		// boundary before any piercing rule. An agent delegated credential
		// may send a direct message to the route's own agent only, and
		// pierces no message mode (.design/agent-delegation.md §12.3).
		Principals:       []PrincipalKind{PrincipalUser, PrincipalAgent, PrincipalAgentDelegated},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialScopedUAT, CredentialAgentJWT, CredentialDelegatedAgent},
		ResourceResolver: "agent-from-url",
		BasePermission:   "agent.message",
		Effects:          []SecurityEffect{EffectEmitExternal},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		ExternalPolicy: &ExternalEffectPolicy{
			DeliveryMode:   DeliveryFireAndForget,
			FailureMode:    FailureLogAndContinue,
			IdempotencyKey: "message ID",
			RetryPolicy:    "no retry for user-sent messages",
			AuthBeforeEmit: true,
		},
		AuditObligation: &AuditObligation{
			EventType:              "agent.message.send",
			ContextFields:          []string{"actor_id", "project_id"},
			AfterFields:            []string{"message_id", "target_agent_id"},
			Atomic:                 false,
			NonAtomicJustification: "Message dispatch is fire-and-forget; audit recorded before dispatch",
		},
		DenialCodes: []DenialCode{DenialForbidden},
		TestRefs:    []TestRef{{Package: "pkg/hub", Function: "TestBearerDispositionMatrix_CatalogEntryPoints"}},
		Bearer:      AdmitOn(BearerTargetAgentRecord, BearerBoundaryProject, BearerBoundaryHub),
	},
	{
		ID:          "agent.attach",
		Domain:      "agent",
		Description: "Attach to an agent session via WebSocket. A session opened by a token closes with 4401 once the token stops validating and 4403 once it loses agent.attach",
		EntryPoints: []EntryPoint{
			// The live route dispatches on /pty (pkg/hub/pty_handlers.go
			// handleAgentPTY, invoked from handlers_agents_core.go's
			// action == "pty" branch), not /attach.
			// TestAgentAttachCatalogMatchesRoute (authzop/drift_test.go)
			// pins this entry point to the live route.
			{Kind: EntryPointWebSocket, Pattern: "/api/v1/agents/{id}/pty", Method: "GET"},
		},
		// An agent delegated credential is authorized at the handshake
		// only, on the broker terminal path; its established session is
		// not re-checked (.design/agent-delegation.md §16.6).
		Principals:       []PrincipalKind{PrincipalUser, PrincipalAgent, PrincipalAgentDelegated},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialScopedUAT, CredentialAgentJWT, CredentialDelegatedAgent},
		ResourceResolver: "agent-from-url",
		BasePermission:   "agent.attach",
		Effects:          []SecurityEffect{EffectReadOne},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden},
		TestRefs:         []TestRef{{Package: "pkg/hub/authzop", Function: "TestCatalogValidation"}},
		Bearer:           AdmitOn(BearerTargetAgentRecord, BearerBoundaryProject, BearerBoundaryHub),
	},
	{
		ID:          "agent.portaccess",
		Domain:      "agent",
		Description: "Access forwarded ports on an agent",
		EntryPoints: []EntryPoint{
			// port_forward_handlers.go's proxyAgentPort (invoked from
			// handleAgentPorts for the "{port}/proxy" and "{port}/proxy/*"
			// suffixes) authorizes via authorizePortAccess for EVERY HTTP
			// method and any subpath after "/proxy" — there is no
			// method-based routing before that authorization check. Entry
			// points are representative, not exhaustive: the schema has no
			// wildcard method or pattern, and this route accepts every
			// HTTP method on ".../proxy" and any subpath. GET/POST/PUT/
			// DELETE and one subpath are listed as representatives.
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/ports/{port}/proxy", Method: "GET"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/ports/{port}/proxy", Method: "POST"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/ports/{port}/proxy", Method: "PUT"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/ports/{port}/proxy", Method: "DELETE"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/ports/{port}/proxy/{subpath}", Method: "GET"},
		},
		// authorizePortAccess (port_forward_handlers.go) also admits an agent
		// identity directly, without calling CheckAccess, when the agent
		// matches the target agent's own ID/project (self-access) — a second
		// principal/credential this route genuinely accepts, distinct from
		// the CheckAccess-gated user path BasePermission describes.
		Principals:       []PrincipalKind{PrincipalUser, PrincipalAgent},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialScopedUAT, CredentialAgentJWT},
		ResourceResolver: "agent-from-url",
		BasePermission:   "agent.port_access",
		Effects:          []SecurityEffect{EffectReadOne},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden},
		TestRefs:         []TestRef{{Package: "pkg/hub/authzop", Function: "TestCatalogValidation"}},
		Bearer:           AdmitOn(BearerTargetAgentRecord, BearerBoundaryProject, BearerBoundaryHub),
	},
	{
		ID:          "agent.port.list",
		Domain:      "agent",
		Description: "List an agent's exposed ports",
		EntryPoints: []EntryPoint{
			// listAgentPorts authorizes agent.read on the agent through
			// authorizePortAccess, which also admits the agent itself.
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/ports", Method: "GET"},
		},
		Principals:       []PrincipalKind{PrincipalUser, PrincipalAgent},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialScopedUAT, CredentialAgentJWT},
		ResourceResolver: "agent-from-url",
		BasePermission:   "agent.read",
		Effects:          []SecurityEffect{EffectReadOne},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden},
		TestRefs:         []TestRef{{Package: "pkg/hub", Function: "TestBearerDispositionMatrix_CatalogEntryPoints"}},
		Bearer:           AdmitOn(BearerTargetAgentRecord, BearerBoundaryProject, BearerBoundaryHub),
	},
	{
		ID:          "agent.port.register",
		Domain:      "agent",
		Description: "Register, delete or clear an agent's exposed ports",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/ports", Method: "POST"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/ports/{port}", Method: "DELETE"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/ports", Method: "DELETE"},
		},
		// authorizePortRegistration: the agent itself with the port-forward
		// scope, or a user with agent.port_access on the agent record and
		// agent.port_access at hub level (for a token, the record check
		// needs the selector and boundary, and the hub-level check applies
		// to the holder). The loopback-host rule, the reserved-port list and
		// the per-agent port limit apply to every caller.
		Principals:       []PrincipalKind{PrincipalUser, PrincipalAgent},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialScopedUAT, CredentialAgentJWT},
		ResourceResolver: "agent-from-url",
		BasePermission:   "agent.port_access",
		Effects:          []SecurityEffect{EffectUpdateResource},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden, DenialConflict},
		TestRefs: []TestRef{
			{Package: "pkg/hub", Function: "TestPortRegistration_UsesAgentRecordTarget"},
			{Package: "pkg/hub", Function: "TestPortManageToken_RequiresSelectorBoundaryAndHubLevelHolder"},
		},
		Bearer: AdmitOn(BearerTargetAgentRecord, BearerBoundaryProject, BearerBoundaryHub),
	},
	{
		ID:          "agent.port.tunnel",
		Domain:      "agent",
		Description: "Open the calling agent's own port tunnel",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointWebSocket, Pattern: "/api/v1/agents/{id}/ports/tunnel", Method: "GET"},
		},
		Principals:       []PrincipalKind{PrincipalAgent},
		Credentials:      []CredentialKind{CredentialAgentJWT},
		ResourceResolver: "agent-self",
		Effects:          []SecurityEffect{EffectUpdateResource},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden},
		TestRefs:         []TestRef{{Package: "pkg/hub", Function: "TestPortTunnel_OnlyTheAgentItself"}},
		Exemptions: []Exemption{{
			Kind:   ExemptionInternalOnly,
			Reason: "Only the agent itself opens its port tunnel, with its own agent JWT and the port-forward scope; every user is refused",
			Scope:  "agent self access",
			Waives: []WaivedObligation{WaiveBasePermission},
		}},
		Bearer: BearerDisposition{Kind: BearerNonUser, Pin: "TestPortTunnel_OnlyTheAgentItself"},
	},
	{
		ID:          "agent.setmessagemode",
		Domain:      "agent",
		Description: "Change an agent's message mode",
		EntryPoints: []EntryPoint{
			// The set_message_mode action is dispatched through the
			// generic, POST-only agent-action gate (handleAgentAction,
			// handlers_agents_core.go), not a PUT on a dedicated
			// "message-mode" sub-resource. Both the agent-scoped and
			// project-scoped forms reach handleSetMessageMode.
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/set_message_mode", Method: "POST"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/projects/{projectId}/agents/{id}/set_message_mode", Method: "POST"},
		},
		// handleSetMessageMode also admits a full-role agent of the same
		// project. A user, with a session or a token, is refused when a
		// project admin who is not a lineage owner; granting hub mode with a
		// token needs a hub boundary (AuthorizeMessageModeGrant).
		Principals:       []PrincipalKind{PrincipalUser, PrincipalAgent},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialScopedUAT, CredentialAgentJWT},
		ResourceResolver: "agent-from-url",
		BasePermission:   "agent.set_message_mode",
		Effects:          []SecurityEffect{EffectUpdateResource},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden},
		TestRefs: []TestRef{
			{Package: "pkg/hub/authzop", Function: "TestCatalogValidation"},
			{Package: "pkg/hub", Function: "TestSetMessageModeToken_ProjectAdminDenialStillApplies"},
		},
		Bearer: AdmitOn(BearerTargetAgentRecord, BearerBoundaryProject, BearerBoundaryHub),
	},
	{
		ID:          "agent.token.refresh",
		Domain:      "agent",
		Description: "Refresh the calling agent's own hub token",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/token/refresh", Method: "POST", Response: ResponseCredential},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/refresh-token", Method: "POST", Response: ResponseCredential},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/jira-token", Method: "POST", Response: ResponseCredential},
		},
		Principals:       []PrincipalKind{PrincipalAgent},
		Credentials:      []CredentialKind{CredentialAgentJWT},
		ResourceResolver: "agent-self",
		Effects:          []SecurityEffect{EffectUpdateResource},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden},
		TestRefs:         []TestRef{{Package: "pkg/hub", Function: "TestBearerDisposition_EveryRoutePatternCovered"}},
		Exemptions: []Exemption{{
			Kind:   ExemptionInternalOnly,
			Reason: "The agent authenticates with its own agent JWT for its own record; no user permission applies",
			Scope:  "agent self access",
			Waives: []WaivedObligation{WaiveBasePermission},
		}},
		Bearer: NonUser(),
	},
	{
		ID:          "agent.outbound.message",
		Domain:      "agent",
		Description: "Deliver an outbound message from the calling agent",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/outbound-message", Method: "POST"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/projects/{projectId}/agents/{id}/outbound-message", Method: "POST"},
		},
		Principals:       []PrincipalKind{PrincipalAgent},
		Credentials:      []CredentialKind{CredentialAgentJWT},
		ResourceResolver: "agent-self",
		Effects:          []SecurityEffect{EffectCreateResource},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden},
		TestRefs:         []TestRef{{Package: "pkg/hub", Function: "TestBearerDisposition_EveryRoutePatternCovered"}},
		Exemptions: []Exemption{{
			Kind:   ExemptionInternalOnly,
			Reason: "The agent authenticates with its own agent JWT for its own record; no user permission applies",
			Scope:  "agent self access",
			Waives: []WaivedObligation{WaiveBasePermission},
		}},
		Bearer: NonUser(),
	},
	{
		ID:          "agent.metrics.report",
		Domain:      "agent",
		Description: "Report runtime metrics for the calling agent",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/metrics", Method: "POST"},
		},
		Principals:       []PrincipalKind{PrincipalAgent},
		Credentials:      []CredentialKind{CredentialAgentJWT},
		ResourceResolver: "agent-self",
		Effects:          []SecurityEffect{EffectUpdateResource},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden},
		TestRefs:         []TestRef{{Package: "pkg/hub", Function: "TestBearerDisposition_EveryRoutePatternCovered"}},
		Exemptions: []Exemption{{
			Kind:   ExemptionInternalOnly,
			Reason: "The agent authenticates with its own agent JWT for its own record; no user permission applies",
			Scope:  "agent self access",
			Waives: []WaivedObligation{WaiveBasePermission},
		}},
		Bearer: NonUser(),
	},
	{
		ID:          "agent.usage.read",
		Domain:      "agent",
		Description: "Read an agent's Track 1 token usage summary and meter health (behind tokenomics.usage_ledger)",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/usage", Method: "GET"},
		},
		Principals:       []PrincipalKind{PrincipalUser, PrincipalAgent},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialScopedUAT, CredentialAgentJWT},
		ResourceResolver: "agent-from-url",
		BasePermission:   "agent.read",
		Effects:          []SecurityEffect{EffectReadOne},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden},
		TestRefs:         []TestRef{{Package: "pkg/hub", Function: "TestBearerDispositionMatrix_CatalogEntryPoints"}},
		Bearer:           AdmitOn(BearerTargetAgentRecord, BearerBoundaryProject, BearerBoundaryHub),
	},
	{
		ID:          "agent.usage.ingest",
		Domain:      "agent",
		Description: "Ingest canonical Track 1 usage events and meter health heartbeats for the calling agent (behind tokenomics.usage_ledger)",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/usage/events", Method: "POST"},
		},
		Principals:       []PrincipalKind{PrincipalAgent},
		Credentials:      []CredentialKind{CredentialAgentJWT},
		ResourceResolver: "agent-self",
		Effects:          []SecurityEffect{EffectUpdateResource},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden},
		TestRefs:         []TestRef{{Package: "pkg/hub", Function: "TestBearerDisposition_EveryRoutePatternCovered"}},
		Exemptions: []Exemption{{
			Kind:   ExemptionInternalOnly,
			Reason: "The agent authenticates with its own agent JWT for its own usage ledger; no user permission applies",
			Scope:  "agent self access",
			Waives: []WaivedObligation{WaiveBasePermission},
		}},
		Bearer: NonUser(),
	},
	{
		ID:          "agent.usage.capabilities",
		Domain:      "agent",
		Description: "Probe Hub Track 1 usage ingest capabilities for the calling agent (behind tokenomics.usage_ledger)",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/usage/capabilities", Method: "GET"},
		},
		Principals:       []PrincipalKind{PrincipalAgent},
		Credentials:      []CredentialKind{CredentialAgentJWT},
		ResourceResolver: "agent-self",
		Effects:          []SecurityEffect{EffectReadOne},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden},
		TestRefs:         []TestRef{{Package: "pkg/hub", Function: "TestBearerDisposition_EveryRoutePatternCovered"}},
		Exemptions: []Exemption{{
			Kind:   ExemptionInternalOnly,
			Reason: "The agent authenticates with its own agent JWT for its own usage capability probe; no user permission applies",
			Scope:  "agent self access",
			Waives: []WaivedObligation{WaiveBasePermission},
		}},
		Bearer: NonUser(),
	},
	{
		ID:          "agent.trajectory.segments.prepare",
		Domain:      "agent",
		Description: "Prepare a Track 2 raw trajectory segment upload and issue a short-lived no-overwrite upload URL for the calling agent (behind tokenomics.trajectory_capture)",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/trajectory/segments:prepare", Method: "POST", Response: ResponseCredential},
		},
		Principals:       []PrincipalKind{PrincipalAgent},
		Credentials:      []CredentialKind{CredentialAgentJWT},
		ResourceResolver: "agent-self",
		Effects:          []SecurityEffect{EffectUpdateResource},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden},
		TestRefs:         []TestRef{{Package: "pkg/hub", Function: "TestBearerDisposition_EveryRoutePatternCovered"}},
		Exemptions: []Exemption{{
			Kind:   ExemptionInternalOnly,
			Reason: "The agent authenticates with its own agent JWT for its own trajectory segment prepare; no user permission applies",
			Scope:  "agent self access",
			Waives: []WaivedObligation{WaiveBasePermission},
		}},
		Bearer: NonUser(),
	},
	{
		ID:          "agent.trajectory.segments.commit",
		Domain:      "agent",
		Description: "Verify and commit a prepared Track 2 raw trajectory segment and write its Hub-authored manifest for the calling agent (behind tokenomics.trajectory_capture)",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/trajectory/segments:commit", Method: "POST"},
		},
		Principals:       []PrincipalKind{PrincipalAgent},
		Credentials:      []CredentialKind{CredentialAgentJWT},
		ResourceResolver: "agent-self",
		Effects:          []SecurityEffect{EffectUpdateResource},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden},
		TestRefs:         []TestRef{{Package: "pkg/hub", Function: "TestBearerDisposition_EveryRoutePatternCovered"}},
		Exemptions: []Exemption{{
			Kind:   ExemptionInternalOnly,
			Reason: "The agent authenticates with its own agent JWT for its own trajectory segment commit; no user permission applies",
			Scope:  "agent self access",
			Waives: []WaivedObligation{WaiveBasePermission},
		}},
		Bearer: NonUser(),
	},
	{
		ID:          "agent.trajectory.segments.content",
		Domain:      "agent",
		Description: "Upload raw trajectory segment bytes via Hub-proxied no-overwrite PUT with HMAC capability URL and agent JWT (behind tokenomics.trajectory_capture)",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/trajectory/segments/{segmentId}/content", Method: "PUT"},
		},
		Principals:       []PrincipalKind{PrincipalAgent},
		Credentials:      []CredentialKind{CredentialAgentJWT},
		ResourceResolver: "agent-self",
		Effects:          []SecurityEffect{EffectUpdateResource},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden},
		TestRefs:         []TestRef{{Package: "pkg/hub", Function: "TestBearerDisposition_EveryRoutePatternCovered"}},
		Exemptions: []Exemption{{
			Kind:   ExemptionInternalOnly,
			Reason: "The agent authenticates with its own agent JWT and a Hub-issued HMAC capability URL for its own trajectory segment upload; no user permission applies",
			Scope:  "agent self access",
			Waives: []WaivedObligation{WaiveBasePermission},
		}},
		Bearer: NonUser(),
	},
	{
		ID:          "project.trajectory.segments.list",
		Domain:      "project",
		Description: "List committed Track 2 raw trajectory segment metadata for an agent (behind tokenomics.trajectory_capture; requires project.trajectory.read on the agent's project; session or UAT with project_trajectory:read; agent tokens barred)",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/trajectory/segments", Method: "GET"},
		},
		Principals:       []PrincipalKind{PrincipalUser},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialScopedUAT},
		ResourceResolver: "agent-from-url",
		BasePermission:   "project.trajectory.read",
		Effects:          []SecurityEffect{EffectReadOne},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden, DenialCredentialInsufficient},
		TestRefs:         []TestRef{{Package: "pkg/hub", Function: "TestBearerDispositionMatrix_CatalogEntryPoints"}},
		Bearer:           AdmitOn(BearerTargetAgentRecord, BearerBoundaryProject, BearerBoundaryHub),
	},
	{
		ID:          "project.trajectory.segments.download",
		Domain:      "project",
		Description: "Issue a short-lived signed GET URL for a committed Track 2 raw trajectory segment (and optional manifest) after synchronously writing a mandatory read-audit row (behind tokenomics.trajectory_capture; requires project.trajectory.read on the agent's project; session or UAT with project_trajectory:read; agent tokens barred)",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/trajectory/segments/{segmentId}/download", Method: "GET", Response: ResponseCredential},
		},
		Principals:       []PrincipalKind{PrincipalUser},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialScopedUAT},
		ResourceResolver: "agent-from-url",
		BasePermission:   "project.trajectory.read",
		Effects:          []SecurityEffect{EffectReadOne},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden, DenialCredentialInsufficient},
		TestRefs:         []TestRef{{Package: "pkg/hub", Function: "TestBearerDispositionMatrix_CatalogEntryPoints"}},
		Bearer:           AdmitOn(BearerTargetAgentRecord, BearerBoundaryProject, BearerBoundaryHub),
	},
	{
		ID:          "agent.trajectory.segments.content.read",
		Domain:      "agent",
		Description: "Download committed Track 2 raw trajectory segment or manifest bytes via a Hub-issued short-lived HMAC capability URL issued by the audit-logged download endpoint (behind tokenomics.trajectory_capture)",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/trajectory/segments/{segmentId}/content", Method: "GET"},
		},
		ResourceResolver: "agent-from-url",
		Effects:          []SecurityEffect{EffectReadOne},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		TestRefs:         []TestRef{{Package: "pkg/hub", Function: "TestTrajectoryRead_LocalHMACDownloadEndToEnd"}},
		Exemptions: []Exemption{{
			Kind:   ExemptionPublicEndpoint,
			Reason: "Capability URL: the short-lived HMAC signature issued by the audit-logged trajectory segment download endpoint authorizes reading one segment or manifest object, with no principal",
			Scope:  "signed trajectory segment content download",
			Waives: []WaivedObligation{WaivePrincipals, WaiveCredentials, WaiveBasePermission, WaiveDenialCodes},
		}},
		Bearer: NonUser(),
	},
	{
		ID:          "project.trajectory.runs.list",
		Domain:      "project",
		Description: "List Track 2 trajectory runs and conversion status for an agent (behind tokenomics.trajectory_capture; requires project.trajectory.read on the agent's project; session or UAT with project_trajectory:read; agent tokens barred)",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/trajectory/runs", Method: "GET"},
		},
		Principals:       []PrincipalKind{PrincipalUser},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialScopedUAT},
		ResourceResolver: "agent-from-url",
		BasePermission:   "project.trajectory.read",
		Effects:          []SecurityEffect{EffectReadOne},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden, DenialCredentialInsufficient},
		TestRefs:         []TestRef{{Package: "pkg/hub", Function: "TestBearerDispositionMatrix_CatalogEntryPoints"}},
		Bearer:           AdmitOn(BearerTargetAgentRecord, BearerBoundaryProject, BearerBoundaryHub),
	},
	{
		ID:          "project.trajectory.sessions.list",
		Domain:      "project",
		Description: "List converted ATIF sessions from the latest complete session index for a run (behind tokenomics.trajectory_capture; requires project.trajectory.read on the agent's project; session or UAT with project_trajectory:read; agent tokens barred)",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/trajectory/runs/{runId}/sessions", Method: "GET"},
		},
		Principals:       []PrincipalKind{PrincipalUser},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialScopedUAT},
		ResourceResolver: "agent-from-url",
		BasePermission:   "project.trajectory.read",
		Effects:          []SecurityEffect{EffectReadOne},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden, DenialCredentialInsufficient},
		TestRefs:         []TestRef{{Package: "pkg/hub", Function: "TestBearerDispositionMatrix_CatalogEntryPoints"}},
		Bearer:           AdmitOn(BearerTargetAgentRecord, BearerBoundaryProject, BearerBoundaryHub),
	},
	{
		ID:          "project.trajectory.sessions.download",
		Domain:      "project",
		Description: "Issue a short-lived signed GET URL (or same-origin Hub-proxied HMAC content URL with ?mode=view) for one converted ATIF session object after synchronously writing a mandatory read-audit row (behind tokenomics.trajectory_capture; requires project.trajectory.read on the agent's project; session or UAT with project_trajectory:read; agent tokens barred)",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/trajectory/runs/{runId}/sessions/{sessionId}/download", Method: "GET", Response: ResponseCredential},
		},
		Principals:       []PrincipalKind{PrincipalUser},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialScopedUAT},
		ResourceResolver: "agent-from-url",
		BasePermission:   "project.trajectory.read",
		Effects:          []SecurityEffect{EffectReadOne},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden, DenialCredentialInsufficient},
		TestRefs:         []TestRef{{Package: "pkg/hub", Function: "TestBearerDispositionMatrix_CatalogEntryPoints"}},
		Bearer:           AdmitOn(BearerTargetAgentRecord, BearerBoundaryProject, BearerBoundaryHub),
	},
	{
		ID:          "agent.trajectory.sessions.content.read",
		Domain:      "agent",
		Description: "Download converted Track 2 ATIF session bytes via a Hub-issued short-lived HMAC capability URL issued by the audit-logged download endpoint (behind tokenomics.trajectory_capture)",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/trajectory/runs/{runId}/sessions/{sessionId}/content", Method: "GET"},
		},
		ResourceResolver: "agent-from-url",
		Effects:          []SecurityEffect{EffectReadOne},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		TestRefs:         []TestRef{{Package: "pkg/hub", Function: "TestTrajectoryATIF_LocalHMACDownloadEndToEnd"}},
		Exemptions: []Exemption{{
			Kind:   ExemptionPublicEndpoint,
			Reason: "Capability URL: the short-lived HMAC signature issued by the audit-logged trajectory ATIF download endpoint authorizes reading one ATIF session object, with no principal",
			Scope:  "signed trajectory ATIF content download",
			Waives: []WaivedObligation{WaivePrincipals, WaiveCredentials, WaiveBasePermission, WaiveDenialCodes},
		}},
		Bearer: NonUser(),
	},
	{
		ID:          "agent.secrets.access",
		Domain:      "agent",
		Description: "List, read, write and delete the secrets available to the calling agent: its own agent-scoped secrets, its project's and its creating user's. A user-scope write is held as a pending secret for the owner's approval (secret.user.pending.*)",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/secrets", Method: "GET"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/secrets/{key}", Method: "GET", Response: ResponseCredential},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/secrets/{key}", Method: "PUT"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/secrets/{key}", Method: "DELETE"},
		},
		Principals:       []PrincipalKind{PrincipalAgent},
		Credentials:      []CredentialKind{CredentialAgentJWT},
		ResourceResolver: "agent-self",
		Effects:          []SecurityEffect{EffectReadSecret, EffectUpdateResource, EffectDeleteResource},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		AuditObligation: &AuditObligation{
			EventType:     "agent.secrets.access",
			ContextFields: []string{"actor_id", "project_id", "scope"},
			BeforeFields:  []string{"secret_key"},
			Atomic:        true,
		},
		DenialCodes: []DenialCode{DenialForbidden},
		TestRefs:    []TestRef{{Package: "pkg/hub", Function: "TestBearerDisposition_EveryRoutePatternCovered"}},
		Exemptions: []Exemption{{
			Kind:   ExemptionInternalOnly,
			Reason: "The agent authenticates with its own agent JWT, whose subject must match the agent ID in the path; no user permission applies; the project and user scope IDs come from the token",
			Scope:  "agent self access",
			Waives: []WaivedObligation{WaiveBasePermission},
		}},
		Bearer: NonUser(),
	},

	// Stop-all stops the running agents of the fixture server's projects,
	// so its entries come last among the agent operations
	// (TestBearerDispositionMatrix_CatalogEntryPoints runs entries in
	// catalog order).
	{
		ID:          "agent.stopall",
		Domain:      "agent",
		Description: "Stop all running agents on the hub",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/stop-all", Method: "POST"},
		},
		// agent.stop_all is decided on hubScopedResource("agent", "hub"),
		// which resolves to the hub, so a token needs a hub boundary.
		Principals:       []PrincipalKind{PrincipalUser},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialScopedUAT},
		ResourceResolver: "hub-scoped",
		BasePermission:   "agent.stop_all",
		Effects:          []SecurityEffect{EffectUpdateResource},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden},
		TestRefs: []TestRef{
			{Package: "pkg/hub/authzop", Function: "TestCatalogValidation"},
			{Package: "pkg/hub", Function: "TestStopAllHubForm_RequiresStopAllSelectorAndHubBoundary"},
		},
		Bearer: AdmitOn(BearerTargetHubInstance, BearerBoundaryHub),
	},
	{
		ID:          "agent.stopall.project",
		Domain:      "agent",
		Description: "Stop all running agents in a project",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/projects/{projectId}/agents/stop-all", Method: "POST"},
		},
		// A holder of agent.stop_all on the project stops all its agents.
		// Another project member stops only the agents the per-agent
		// lifecycle rule allows.
		Principals:       []PrincipalKind{PrincipalUser},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialScopedUAT},
		ResourceResolver: "project-from-url",
		BasePermission:   "agent.stop_all",
		Effects:          []SecurityEffect{EffectUpdateResource},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden},
		TestRefs:         []TestRef{{Package: "pkg/hub", Function: "TestStopAllHubForm_RequiresStopAllSelectorAndHubBoundary"}},
		Bearer:           AdmitOn(BearerTargetProjectPath, BearerBoundaryProject, BearerBoundaryHub),
	},
	{
		ID:          "agent.mcpauth.create",
		Domain:      "agent",
		Description: "Start a native MCP client OAuth login or health-check attempt on an agent. Requires an interactive local human session, caller == agent.created_by, live agent.attach, and hub.mcp_client_auth enabled (404 while off). Agents, visitors, and UATs are refused.",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/mcp-auth/attempts", Method: "POST"},
		},
		Principals:       []PrincipalKind{PrincipalUser},
		Credentials:      []CredentialKind{CredentialSessionJWT},
		ResourceResolver: "agent-from-url",
		BasePermission:   "agent.attach",
		Effects:          []SecurityEffect{EffectCreateResource, EffectEmitExternal},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		ExternalPolicy: &ExternalEffectPolicy{
			DeliveryMode:   DeliveryFireAndForget,
			FailureMode:    FailureLogAndContinue,
			IdempotencyKey: "request_id",
			RetryPolicy:    "unique (owner_user_id, request_id) replays identical parameters or returns 409 on changed parameters; broker mutex enforces single active attempt per (hub_id, project_id, container_id, server_name)",
			AuthBeforeEmit: true,
		},
		AuditObligation: &AuditObligation{
			EventType:              "agent.mcpauth.create",
			ContextFields:          []string{"actor_id", "agent_id", "attempt_id", "server_name", "mode"},
			AfterFields:            []string{"attempt_id", "state", "version"},
			Atomic:                 false,
			NonAtomicJustification: "Attempt row is committed before broker dispatch; audit records metadata only (never OAuth URLs or tokens)",
		},
		DenialCodes: []DenialCode{DenialForbidden, DenialResourceNotFound, DenialConflict},
		TestRefs: []TestRef{
			{Package: "pkg/hub", Function: "TestMCPAuth_EndToEndAndAuthz"},
		},
		Bearer: SessionOnly(ReasonInteractiveState),
	},
	{
		ID:          "agent.mcpauth.read",
		Domain:      "agent",
		Description: "Poll sanitized status of an MCP client auth attempt. Requires an interactive local human session, caller == agent.created_by == attempt.owner_user_id, live agent.attach, and hub.mcp_client_auth enabled (404 while off). Returns nondisclosing 404 for unauthorized IDs.",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/mcp-auth/attempts", Method: "GET"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/mcp-auth/attempts/{attemptId}", Method: "GET"},
		},
		Principals:       []PrincipalKind{PrincipalUser},
		Credentials:      []CredentialKind{CredentialSessionJWT},
		ResourceResolver: "agent-from-url",
		BasePermission:   "agent.attach",
		Effects:          []SecurityEffect{EffectReadOne},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden, DenialResourceNotFound},
		TestRefs: []TestRef{
			{Package: "pkg/hub", Function: "TestMCPAuth_EndToEndAndAuthz"},
		},
		Bearer: SessionOnly(ReasonInteractiveState),
	},
	{
		ID:          "agent.mcpauth.authorizationlink",
		Domain:      "agent",
		Description: "Fetch the in-memory OAuth authorization link for an awaiting MCP client auth attempt. Sets Cache-Control: no-store and Referrer-Policy: no-referrer, bypasses response compression, and never persists the URL. Requires an interactive local human session, caller == agent.created_by == attempt.owner_user_id, live agent.attach, and hub.mcp_client_auth enabled (404 while off).",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/mcp-auth/attempts/{attemptId}/authorization-link", Method: "POST", Response: ResponseCredential},
		},
		Principals:       []PrincipalKind{PrincipalUser},
		Credentials:      []CredentialKind{CredentialSessionJWT},
		ResourceResolver: "agent-from-url",
		BasePermission:   "agent.attach",
		Effects:          []SecurityEffect{EffectReadOne},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden, DenialResourceNotFound, DenialConflict},
		TestRefs: []TestRef{
			{Package: "pkg/hub", Function: "TestMCPAuth_EndToEndAndAuthz"},
		},
		Bearer: SessionOnly(ReasonInteractiveState),
	},
	{
		ID:          "agent.mcpauth.check",
		Domain:      "agent",
		Description: "Trigger a native MCP server health check on an authorized or verification_failed attempt. Requires an interactive local human session, caller == agent.created_by == attempt.owner_user_id, live agent.attach, and hub.mcp_client_auth enabled (404 while off).",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/mcp-auth/attempts/{attemptId}/check", Method: "POST"},
		},
		Principals:       []PrincipalKind{PrincipalUser},
		Credentials:      []CredentialKind{CredentialSessionJWT},
		ResourceResolver: "agent-from-url",
		BasePermission:   "agent.attach",
		Effects:          []SecurityEffect{EffectUpdateResource, EffectEmitExternal},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		ExternalPolicy: &ExternalEffectPolicy{
			DeliveryMode:   DeliveryFireAndForget,
			FailureMode:    FailureLogAndContinue,
			IdempotencyKey: "expected_version",
			RetryPolicy:    "duplicate check while checking returns 202 idempotently; CAS enforces state IN (authorized, verification_failed)",
			AuthBeforeEmit: true,
		},
		AuditObligation: &AuditObligation{
			EventType:              "agent.mcpauth.check",
			ContextFields:          []string{"actor_id", "agent_id", "attempt_id", "server_name"},
			AfterFields:            []string{"attempt_id", "state", "version"},
			Atomic:                 false,
			NonAtomicJustification: "CAS transition to checking commits before broker health check dispatch",
		},
		DenialCodes: []DenialCode{DenialForbidden, DenialResourceNotFound, DenialConflict},
		TestRefs: []TestRef{
			{Package: "pkg/hub", Function: "TestMCPAuth_EndToEndAndAuthz"},
		},
		Bearer: SessionOnly(ReasonInteractiveState),
	},
	{
		ID:          "agent.mcpauth.cancel",
		Domain:      "agent",
		Description: "Cancel an active MCP client auth attempt via CAS and terminate its container-side process. Requires an interactive local human session, caller == agent.created_by == attempt.owner_user_id, live agent.attach, and hub.mcp_client_auth enabled (404 while off).",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/agents/{id}/mcp-auth/attempts/{attemptId}/cancel", Method: "POST"},
		},
		Principals:       []PrincipalKind{PrincipalUser},
		Credentials:      []CredentialKind{CredentialSessionJWT},
		ResourceResolver: "agent-from-url",
		BasePermission:   "agent.attach",
		Effects:          []SecurityEffect{EffectUpdateResource, EffectEmitExternal},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		ExternalPolicy: &ExternalEffectPolicy{
			DeliveryMode:   DeliveryFireAndForget,
			FailureMode:    FailureLogAndContinue,
			IdempotencyKey: "expected_version",
			RetryPolicy:    "repeated cancellation returns current terminal state; never rewrites ready",
			AuthBeforeEmit: true,
		},
		AuditObligation: &AuditObligation{
			EventType:              "agent.mcpauth.cancel",
			ContextFields:          []string{"actor_id", "agent_id", "attempt_id", "server_name"},
			AfterFields:            []string{"attempt_id", "state", "version"},
			Atomic:                 false,
			NonAtomicJustification: "CAS transition to cancelled commits before best-effort broker process termination",
		},
		DenialCodes: []DenialCode{DenialForbidden, DenialResourceNotFound, DenialConflict},
		TestRefs: []TestRef{
			{Package: "pkg/hub", Function: "TestMCPAuth_EndToEndAndAuthz"},
		},
		Bearer: SessionOnly(ReasonInteractiveState),
	},
}
