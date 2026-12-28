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

// desktopOperations catalogues the Project Desktops routes served by
// pkg/hub/desktops.
var desktopOperations = []OperationSpec{
	{
		ID:          "desktop.list",
		Domain:      "desktop",
		Description: "List the live desktops of a project with sanitized control state and participants. Needs project read access. 404 while the hub.desktops experiment is off; 403 when the project is not opted in (label scion.dev/desktops)",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/projects/{id}/desktops", Method: "GET"},
		},
		Principals:       []PrincipalKind{PrincipalUser, PrincipalAgent},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialAgentJWT},
		ResourceResolver: "project-from-url",
		BasePermission:   "project.read",
		Effects:          []SecurityEffect{EffectListScoped},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden, DenialResourceNotFound},
		TestRefs: []TestRef{
			{Package: "pkg/hub/desktops", Function: "TestComponent_ExperimentGating_AndSeparateProjectEligibility"},
		},
		Bearer: SessionOnly(ReasonInteractiveState),
	},
	{
		ID:          "desktop.create",
		Domain:      "desktop",
		Description: "Create a desktop on an eligible broker for a project, recording the caller as its owner participant. Needs project update access. 404 while the hub.desktops experiment is off; 403 when the project is not opted in (label scion.dev/desktops)",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/projects/{id}/desktops", Method: "POST"},
		},
		Principals:       []PrincipalKind{PrincipalUser, PrincipalAgent},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialAgentJWT},
		ResourceResolver: "project-from-url",
		BasePermission:   "project.update",
		Effects:          []SecurityEffect{EffectCreateResource},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden, DenialResourceNotFound},
		TestRefs: []TestRef{
			{Package: "pkg/hub/desktops", Function: "TestComponent_BrokerEligibility_AgentOnlyRejected_DesktopOnlyZeroAgentsAdmitted"},
			{Package: "pkg/hub/desktops", Function: "TestComponent_CreateDesktop_OwnerUpsertFailureCompensatesWithoutLeak"},
		},
		Exemptions: []Exemption{{
			Kind:   ExemptionAuthenticationOnly,
			Reason: "The desktops handler records no audit event for this mutation; the desktop and participant rows carry created_by_id, timestamps and soft-delete state",
			Scope:  "Project Desktops handler mutation",
			Waives: []WaivedObligation{WaiveAuditObligation},
		}},
		Bearer: SessionOnly(ReasonInteractiveState),
	},
	{
		ID:          "desktop.read",
		Domain:      "desktop",
		Description: "Read one desktop with sanitized control state and participants. Needs project read access; a deleted desktop is 404. 404 while the hub.desktops experiment is off; 403 when the project is not opted in (label scion.dev/desktops)",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/desktops/{id}", Method: "GET"},
		},
		Principals:       []PrincipalKind{PrincipalUser, PrincipalAgent},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialAgentJWT},
		ResourceResolver: "desktop-project",
		BasePermission:   "project.read",
		Effects:          []SecurityEffect{EffectReadOne},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden, DenialResourceNotFound},
		TestRefs: []TestRef{
			{Package: "pkg/hub/desktops", Function: "TestComponent_ProjectAccessEnforcementAndServerDerivedGrantSource"},
		},
		Bearer: SessionOnly(ReasonInteractiveState),
	},
	{
		ID:          "desktop.delete",
		Domain:      "desktop",
		Description: "Delete a desktop and release its broker allocation. Needs project update access and the desktop owner role or hub admin. Still allowed when the experiment or project opt-in was turned off, so live allocations are never stranded; repeat deletes are idempotent",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/desktops/{id}", Method: "DELETE"},
		},
		Principals:       []PrincipalKind{PrincipalUser, PrincipalAgent},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialAgentJWT},
		ResourceResolver: "desktop-project",
		BasePermission:   "project.update",
		Effects:          []SecurityEffect{EffectDeleteResource},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden, DenialResourceNotFound},
		TestRefs: []TestRef{
			{Package: "pkg/hub/desktops", Function: "TestComponent_ParticipantsControlHandoff_AndIdempotentDelete"},
			{Package: "pkg/hub/desktops", Function: "TestComponent_RecoverableDelete_BrokerUnreachableThenRecovered"},
		},
		Exemptions: []Exemption{{
			Kind:   ExemptionAuthenticationOnly,
			Reason: "The desktops handler records no audit event for this mutation; the desktop and participant rows carry created_by_id, timestamps and soft-delete state",
			Scope:  "Project Desktops handler mutation",
			Waives: []WaivedObligation{WaiveAuditObligation},
		}},
		Bearer: SessionOnly(ReasonInteractiveState),
	},
	{
		ID:          "desktop.participant.add",
		Domain:      "desktop",
		Description: "Add or update a participant (human or agent principal, role owner, operator or viewer) on a desktop. Needs project update access and the desktop owner role or hub admin; a deleted desktop is 410. 404 while the hub.desktops experiment is off; 403 when the project is not opted in (label scion.dev/desktops)",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/desktops/{id}/participants", Method: "POST"},
		},
		Principals:       []PrincipalKind{PrincipalUser, PrincipalAgent},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialAgentJWT},
		ResourceResolver: "desktop-project",
		BasePermission:   "project.update",
		Effects:          []SecurityEffect{EffectCreateResource},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden, DenialResourceNotFound},
		TestRefs: []TestRef{
			{Package: "pkg/hub/desktops", Function: "TestComponent_ParticipantsControlHandoff_AndIdempotentDelete"},
			{Package: "pkg/hub/desktops", Function: "TestComponent_ProjectAccessEnforcementAndServerDerivedGrantSource"},
		},
		Exemptions: []Exemption{{
			Kind:   ExemptionAuthenticationOnly,
			Reason: "The desktops handler records no audit event for this mutation; the desktop and participant rows carry created_by_id, timestamps and soft-delete state",
			Scope:  "Project Desktops handler mutation",
			Waives: []WaivedObligation{WaiveAuditObligation},
		}},
		Bearer: SessionOnly(ReasonInteractiveState),
	},
	{
		ID:          "desktop.participant.remove",
		Domain:      "desktop",
		Description: "Remove a participant from a desktop. Needs project update access and the desktop owner role or hub admin; a deleted desktop is 410. 404 while the hub.desktops experiment is off; 403 when the project is not opted in (label scion.dev/desktops)",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/desktops/{id}/participants/{principalId}", Method: "DELETE"},
		},
		Principals:       []PrincipalKind{PrincipalUser, PrincipalAgent},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialAgentJWT},
		ResourceResolver: "desktop-project",
		BasePermission:   "project.update",
		Effects:          []SecurityEffect{EffectDeleteResource},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden, DenialResourceNotFound},
		TestRefs: []TestRef{
			{Package: "pkg/hub/desktops", Function: "TestComponent_ParticipantsControlHandoff_AndIdempotentDelete"},
		},
		Exemptions: []Exemption{{
			Kind:   ExemptionAuthenticationOnly,
			Reason: "The desktops handler records no audit event for this mutation; the desktop and participant rows carry created_by_id, timestamps and soft-delete state",
			Scope:  "Project Desktops handler mutation",
			Waives: []WaivedObligation{WaiveAuditObligation},
		}},
		Bearer: SessionOnly(ReasonInteractiveState),
	},
	{
		ID:          "desktop.control.recipients",
		Domain:      "desktop",
		Description: "List live eligible human Owner and Operator viewer tabs that the current active driver may pass control to, excluding the sending tab. Uncached (Cache-Control: no-store); needs project read access and active driver authority on a non-watch-only desktop; a deleted desktop is 410. 404 while the hub.desktops experiment is off; 403 when the project is not opted in (label scion.dev/desktops)",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/desktops/{id}/control/recipients", Method: "GET"},
		},
		Principals:       []PrincipalKind{PrincipalUser, PrincipalAgent},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialAgentJWT},
		ResourceResolver: "desktop-project",
		BasePermission:   "project.read",
		Effects:          []SecurityEffect{EffectListScoped},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden, DenialResourceNotFound, DenialConflict},
		TestRefs: []TestRef{
			{Package: "pkg/hub/desktops", Function: "TestComponent_PassRecipients_TabLabelsAndHandoffRevalidation"},
		},
		Bearer: SessionOnly(ReasonInteractiveState),
	},
	{
		ID:          "desktop.control.move",
		Domain:      "desktop",
		Description: "Move Control Here: the current human active driver moves control to another live viewer tab of the same authenticated human. Explicit intent only (no automatic move on open, focus or reconnect); bound to allocation, session generation, control generation and exact from/to connections; the target must be a continuous eligible participant on a non-watch-only desktop; never falls back to Take or to a sibling tab; a deleted desktop is 410. 404 while the hub.desktops experiment is off; 403 when the project is not opted in (label scion.dev/desktops)",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/desktops/{id}/control/move", Method: "POST"},
		},
		Principals:       []PrincipalKind{PrincipalUser, PrincipalAgent},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialAgentJWT},
		ResourceResolver: "desktop-project",
		BasePermission:   "project.read",
		Effects:          []SecurityEffect{EffectUpdateResource},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden, DenialResourceNotFound, DenialConflict},
		TestRefs: []TestRef{
			{Package: "pkg/hub/desktops", Function: "TestComponent_MoveControlHere_SameHumanExplicitMove"},
			{Package: "pkg/hub/desktops", Function: "TestComponent_MoveControlHere_WatchOnlyRejected"},
		},
		Bearer: SessionOnly(ReasonInteractiveState),
	},
	{
		ID:          "desktop.control.request",
		Domain:      "desktop",
		Description: "Ask for Control queue: an eligible observing human Owner or Operator tab asks the current human driver for control (POST), the requester cancels (DELETE) or the driver declines (POST decline). Requests are bound to the requester's exact connection and the current allocation and generations, are surfaced in the desktop status with sanitized names, never time out into a takeover, and drop on disconnect, demotion, authority loss or any driver or generation change; a deleted desktop is 410. 404 while the hub.desktops experiment is off; 403 when the project is not opted in (label scion.dev/desktops)",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/desktops/{id}/control/requests", Method: "POST"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/desktops/{id}/control/requests/{requestId}", Method: "DELETE"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/desktops/{id}/control/requests/{requestId}/decline", Method: "POST"},
		},
		Principals:       []PrincipalKind{PrincipalUser, PrincipalAgent},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialAgentJWT},
		ResourceResolver: "desktop-project",
		BasePermission:   "project.read",
		Effects:          []SecurityEffect{EffectUpdateResource},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden, DenialResourceNotFound, DenialConflict},
		TestRefs: []TestRef{
			{Package: "pkg/hub/desktops", Function: "TestComponent_ControlRequests_QueueLifecycleAndStalePass"},
		},
		Bearer: SessionOnly(ReasonInteractiveState),
	},
	{
		ID:          "desktop.control",
		Domain:      "desktop",
		Description: "Take, pass, pause, confirm the target of, or acknowledge observation of desktop control (the active operator and generation). Needs project read access; the handler then applies the participant role matrix and generation checks, and a deleted desktop is 410. 404 while the hub.desktops experiment is off; 403 when the project is not opted in (label scion.dev/desktops)",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/desktops/{id}/control/take", Method: "POST"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/desktops/{id}/control/pass", Method: "POST"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/desktops/{id}/control/pause", Method: "POST"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/desktops/{id}/control/confirm-target", Method: "POST"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/desktops/{id}/control/ack-observation", Method: "POST"},
		},
		Principals:       []PrincipalKind{PrincipalUser, PrincipalAgent},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialAgentJWT},
		ResourceResolver: "desktop-project",
		BasePermission:   "project.read",
		Effects:          []SecurityEffect{EffectUpdateResource},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden, DenialResourceNotFound, DenialConflict},
		TestRefs: []TestRef{
			{Package: "pkg/hub/desktops", Function: "TestComponent_ControlAuthorization_ActionMatrixAndConcurrentTakeWithoutExpectedGen"},
			{Package: "pkg/hub/desktops", Function: "TestComponent_HTTPAckObservation_StaleAndWrongConnectionRejected"},
		},
		Bearer: SessionOnly(ReasonInteractiveState),
	},
	{
		ID:          "desktop.stream",
		Domain:      "desktop",
		Description: "Open the desktop frame and input WebSocket stream. Needs project read access and a desktop participant row, rechecked right before the viewer registers; a deleted desktop is 410. 404 while the hub.desktops experiment is off; 403 when the project is not opted in (label scion.dev/desktops)",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointWebSocket, Pattern: "/api/v1/desktops/{id}/stream", Method: "GET"},
		},
		Principals:       []PrincipalKind{PrincipalUser, PrincipalAgent},
		Credentials:      []CredentialKind{CredentialSessionJWT, CredentialAgentJWT},
		ResourceResolver: "desktop-project",
		BasePermission:   "project.read",
		Effects:          []SecurityEffect{EffectReadOne},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden, DenialResourceNotFound},
		TestRefs: []TestRef{
			{Package: "pkg/hub/desktops", Function: "TestComponent_ProjectAccessEnforcementAndServerDerivedGrantSource"},
		},
		Bearer: SessionOnly(ReasonInteractiveState),
	},
}
