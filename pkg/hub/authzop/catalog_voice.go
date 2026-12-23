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

var voiceOperations = []OperationSpec{
	{
		ID:          "voice.session.connect",
		Domain:      "voice",
		Description: "Connect to the shared Hub Voice Mode WebSocket endpoint for interactive human voice sessions (v1 voiceproto). Enforces human-only session authentication, strict same-origin browser upgrade checks, per-user session ownership, and live standing/experiment rechecks; returns 404 before upgrade while hub.voice_mode is off",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointWebSocket, Pattern: "/api/v1/voice/ws", Method: "GET"},
		},
		Principals:       []PrincipalKind{PrincipalUser},
		Credentials:      []CredentialKind{CredentialSessionJWT},
		ResourceResolver: "self-principal",
		Effects:          []SecurityEffect{EffectReadOne},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden, DenialResourceNotFound},
		TestRefs: []TestRef{
			{Package: "pkg/hub/voice", Function: "TestVoiceWS_PrincipalAdmission"},
		},
		Exemptions: []Exemption{{
			Kind:   ExemptionAuthenticationOnly,
			Reason: "Voice Mode connects an interactive human caller to their own user-bound in-memory voice session; no project or agent permission applies at WebSocket connect time",
			Scope:  "caller's own interactive voice session",
			Waives: []WaivedObligation{WaiveBasePermission},
		}},
		Bearer: SessionOnly(ReasonInteractiveState),
	},
	{
		ID:          "voice.catalog.read",
		Domain:      "voice",
		Description: "Read sanitized preset voice options and effective voice resolution for the authenticated interactive human user; returns 404 while hub.voice_mode is off",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/voice/voices", Method: "GET"},
		},
		Principals:       []PrincipalKind{PrincipalUser},
		Credentials:      []CredentialKind{CredentialSessionJWT},
		ResourceResolver: "self-principal",
		Effects:          []SecurityEffect{EffectReadOne},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden, DenialResourceNotFound},
		TestRefs: []TestRef{
			{Package: "pkg/hub", Function: "TestUserVoiceCatalog_AuthorizationAndSanitization"},
		},
		Exemptions: []Exemption{{
			Kind:   ExemptionAuthenticationOnly,
			Reason: "Voice Mode preset catalog returns non-secret provider voice options and the caller's own effective voice resolution for their interactive human session; no project or agent permission applies",
			Scope:  "caller's own interactive voice preferences",
			Waives: []WaivedObligation{WaiveBasePermission},
		}},
		Bearer: SessionOnly(ReasonInteractiveState),
	},
	{
		ID:          "voice.proactive.read",
		Domain:      "voice",
		Description: "Read the authenticated interactive human user's proactive update preferences, per-browser-profile device permissions, or authorized proactive updates feed; returns 404 while hub.voice_mode is off",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/voice/proactive/preferences", Method: "GET"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/voice/proactive/devices/{installationId}", Method: "GET"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/voice/updates", Method: "GET"},
		},
		Principals:       []PrincipalKind{PrincipalUser},
		Credentials:      []CredentialKind{CredentialSessionJWT},
		ResourceResolver: "self-principal",
		Effects:          []SecurityEffect{EffectReadOne},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden, DenialResourceNotFound},
		TestRefs: []TestRef{
			{Package: "pkg/hub", Function: "TestVoiceProactive_FirstProofAndHTTPContract"},
		},
		Exemptions: []Exemption{{
			Kind:   ExemptionAuthenticationOnly,
			Reason: "Proactive update preferences, device permissions, and the live-reverified update feed are scoped to the authenticated interactive human caller's own voice session",
			Scope:  "caller's own interactive voice proactive settings and updates",
			Waives: []WaivedObligation{WaiveBasePermission},
		}},
		Bearer: SessionOnly(ReasonInteractiveState),
	},
	{
		ID:          "voice.proactive.write",
		Domain:      "voice",
		Description: "Update the authenticated interactive human user's proactive update preferences, per-browser-profile device permissions, or apply an item triage action with optimistic-concurrency revisioning; returns 404 while hub.voice_mode is off",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/voice/proactive/preferences", Method: "PUT"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/voice/proactive/devices/{installationId}", Method: "PUT"},
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/voice/updates/{id}/action", Method: "POST"},
		},
		Principals:       []PrincipalKind{PrincipalUser},
		Credentials:      []CredentialKind{CredentialSessionJWT},
		ResourceResolver: "self-principal",
		Effects:          []SecurityEffect{EffectUpdateResource},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden, DenialResourceNotFound},
		TestRefs: []TestRef{
			{Package: "pkg/hub", Function: "TestVoiceProactive_FirstProofAndHTTPContract"},
		},
		Exemptions: []Exemption{{
			Kind:   ExemptionAuthenticationOnly,
			Reason: "Proactive update preference mutations, device permission mutations, and item triage actions apply only to the authenticated interactive human caller's own voice state with live source re-verification",
			Scope:  "caller's own interactive voice proactive settings and updates",
			Waives: []WaivedObligation{WaiveBasePermission},
		}},
		Bearer: SessionOnly(ReasonInteractiveState),
	},
	{
		ID:          "voice.memory.list",
		Domain:      "voice",
		Description: "List the authenticated human caller's non-expired personal Voice Mode memories and pause/version state with live project/agent authorization projection; returns 404 while hub.voice_memory or hub.voice_mode is off",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/voice/memory", Method: "GET"},
		},
		Principals:       []PrincipalKind{PrincipalUser},
		Credentials:      []CredentialKind{CredentialSessionJWT},
		ResourceResolver: "self-principal",
		Effects:          []SecurityEffect{EffectListScoped},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden, DenialResourceNotFound},
		TestRefs: []TestRef{
			{Package: "pkg/hub", Function: "TestVoiceMemory_EndToEndAndSecurityInvariants"},
		},
		Exemptions: []Exemption{{
			Kind:   ExemptionAuthenticationOnly,
			Reason: "Voice Mode personal memory is strictly owner-scoped to the authenticated human user; project and agent references are live-authorized per entry on read",
			Scope:  "caller's own interactive voice memory",
			Waives: []WaivedObligation{WaiveBasePermission},
		}},
		Bearer: SessionOnly(ReasonInteractiveState),
	},
	{
		ID:          "voice.memory.create",
		Domain:      "voice",
		Description: "Create (or atomically replace at the 20-entry limit) a personal Voice Mode memory entry for the authenticated human caller, enforcing secret/approval validation, live project/agent read authorization, and proposal-bound source derivation; returns 404 while hub.voice_memory or hub.voice_mode is off",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/voice/memory", Method: "POST"},
		},
		Principals:       []PrincipalKind{PrincipalUser},
		Credentials:      []CredentialKind{CredentialSessionJWT},
		ResourceResolver: "self-principal",
		Effects:          []SecurityEffect{EffectCreateResource},
		AuditObligation: &AuditObligation{
			EventType:     "voice.memory.create",
			ContextFields: []string{"actor_id", "target_id"},
			AfterFields:   []string{"scope", "kind", "revision", "memory_version"},
			Atomic:        true,
		},
		DelegationKind: DelegationNone,
		AuthorityEval:  AuthorityEvalNone,
		DenialCodes:    []DenialCode{DenialForbidden, DenialResourceNotFound},
		TestRefs: []TestRef{
			{Package: "pkg/hub", Function: "TestVoiceMemory_EndToEndAndSecurityInvariants"},
		},
		Exemptions: []Exemption{{
			Kind:   ExemptionAuthenticationOnly,
			Reason: "Voice Mode personal memory is strictly owner-scoped to the authenticated human user; project and agent references are live-authorized on write",
			Scope:  "caller's own interactive voice memory",
			Waives: []WaivedObligation{WaiveBasePermission},
		}},
		Bearer: SessionOnly(ReasonInteractiveState),
	},
	{
		ID:          "voice.memory.update",
		Domain:      "voice",
		Description: "Update one of the authenticated human caller's personal Voice Mode memory entries with optimistic concurrency (expected_revision) and live project/agent read authorization; returns 404 while hub.voice_memory or hub.voice_mode is off",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/voice/memory/{id}", Method: "PATCH"},
		},
		Principals:       []PrincipalKind{PrincipalUser},
		Credentials:      []CredentialKind{CredentialSessionJWT},
		ResourceResolver: "self-principal",
		Effects:          []SecurityEffect{EffectUpdateResource},
		AuditObligation: &AuditObligation{
			EventType:     "voice.memory.update",
			ContextFields: []string{"actor_id", "target_id"},
			BeforeFields:  []string{"scope", "kind", "revision"},
			AfterFields:   []string{"scope", "kind", "revision", "memory_version"},
			Atomic:        true,
		},
		DelegationKind: DelegationNone,
		AuthorityEval:  AuthorityEvalNone,
		DenialCodes:    []DenialCode{DenialForbidden, DenialResourceNotFound},
		TestRefs: []TestRef{
			{Package: "pkg/hub", Function: "TestVoiceMemory_EndToEndAndSecurityInvariants"},
		},
		Exemptions: []Exemption{{
			Kind:   ExemptionAuthenticationOnly,
			Reason: "Voice Mode personal memory is strictly owner-scoped to the authenticated human user; project and agent references are live-authorized on update",
			Scope:  "caller's own interactive voice memory",
			Waives: []WaivedObligation{WaiveBasePermission},
		}},
		Bearer: SessionOnly(ReasonInteractiveState),
	},
	{
		ID:          "voice.memory.delete",
		Domain:      "voice",
		Description: "Forget one of the authenticated human caller's personal Voice Mode memory entries; returns 404 while hub.voice_memory or hub.voice_mode is off",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/voice/memory/{id}", Method: "DELETE"},
		},
		Principals:       []PrincipalKind{PrincipalUser},
		Credentials:      []CredentialKind{CredentialSessionJWT},
		ResourceResolver: "self-principal",
		Effects:          []SecurityEffect{EffectDeleteResource},
		AuditObligation: &AuditObligation{
			EventType:     "voice.memory.delete",
			ContextFields: []string{"actor_id", "target_id"},
			BeforeFields:  []string{"scope", "kind", "revision"},
			AfterFields:   []string{"memory_version"},
			Atomic:        true,
		},
		DelegationKind: DelegationNone,
		AuthorityEval:  AuthorityEvalNone,
		DenialCodes:    []DenialCode{DenialForbidden, DenialResourceNotFound},
		TestRefs: []TestRef{
			{Package: "pkg/hub", Function: "TestVoiceMemory_EndToEndAndSecurityInvariants"},
		},
		Exemptions: []Exemption{{
			Kind:   ExemptionAuthenticationOnly,
			Reason: "Voice Mode personal memory is strictly owner-scoped to the authenticated human user",
			Scope:  "caller's own interactive voice memory",
			Waives: []WaivedObligation{WaiveBasePermission},
		}},
		Bearer: SessionOnly(ReasonInteractiveState),
	},
	{
		ID:          "voice.memory.clear",
		Domain:      "voice",
		Description: "Clear all personal Voice Mode memory entries owned by the authenticated human caller; returns 404 while hub.voice_memory or hub.voice_mode is off",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/voice/memory/clear", Method: "POST"},
		},
		Principals:       []PrincipalKind{PrincipalUser},
		Credentials:      []CredentialKind{CredentialSessionJWT},
		ResourceResolver: "self-principal",
		Effects:          []SecurityEffect{EffectDeleteResource},
		AuditObligation: &AuditObligation{
			EventType:     "voice.memory.delete",
			ContextFields: []string{"actor_id", "target_id"},
			BeforeFields:  []string{"scope", "kind", "revision"},
			AfterFields:   []string{"memory_version"},
			Atomic:        true,
		},
		DelegationKind: DelegationNone,
		AuthorityEval:  AuthorityEvalNone,
		DenialCodes:    []DenialCode{DenialForbidden, DenialResourceNotFound},
		TestRefs: []TestRef{
			{Package: "pkg/hub", Function: "TestVoiceMemory_EndToEndAndSecurityInvariants"},
		},
		Exemptions: []Exemption{{
			Kind:   ExemptionAuthenticationOnly,
			Reason: "Voice Mode personal memory is strictly owner-scoped to the authenticated human user",
			Scope:  "caller's own interactive voice memory",
			Waives: []WaivedObligation{WaiveBasePermission},
		}},
		Bearer: SessionOnly(ReasonInteractiveState),
	},
	{
		ID:          "voice.memory.pause",
		Domain:      "voice",
		Description: "Pause or resume personal Voice Mode memory for the authenticated human caller; returns 404 while hub.voice_memory or hub.voice_mode is off",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/voice/memory/pause", Method: "PUT"},
		},
		Principals:       []PrincipalKind{PrincipalUser},
		Credentials:      []CredentialKind{CredentialSessionJWT},
		ResourceResolver: "self-principal",
		Effects:          []SecurityEffect{EffectUpdateResource},
		AuditObligation: &AuditObligation{
			EventType:     "voice.memory.update",
			ContextFields: []string{"actor_id", "target_id"},
			BeforeFields:  []string{"scope", "kind", "revision"},
			AfterFields:   []string{"scope", "kind", "revision", "memory_version"},
			Atomic:        true,
		},
		DelegationKind: DelegationNone,
		AuthorityEval:  AuthorityEvalNone,
		DenialCodes:    []DenialCode{DenialForbidden, DenialResourceNotFound},
		TestRefs: []TestRef{
			{Package: "pkg/hub", Function: "TestVoiceMemory_EndToEndAndSecurityInvariants"},
		},
		Exemptions: []Exemption{{
			Kind:   ExemptionAuthenticationOnly,
			Reason: "Voice Mode personal memory is strictly owner-scoped to the authenticated human user",
			Scope:  "caller's own interactive voice memory",
			Waives: []WaivedObligation{WaiveBasePermission},
		}},
		Bearer: SessionOnly(ReasonInteractiveState),
	},
	{
		ID:          "voice.continuity.read",
		Domain:      "voice",
		Description: "Read owner-scoped Voice Mode continuity status (reconciled unresolved send intents, playback lease state, and replay-offered reply IDs) for the authenticated interactive human user; returns 404 while hub.voice_mode is off",
		EntryPoints: []EntryPoint{
			{Kind: EntryPointHTTPRoute, Pattern: "/api/v1/voice/continuity", Method: "GET"},
		},
		Principals:       []PrincipalKind{PrincipalUser},
		Credentials:      []CredentialKind{CredentialSessionJWT},
		ResourceResolver: "self-principal",
		Effects:          []SecurityEffect{EffectReadOne},
		DelegationKind:   DelegationNone,
		AuthorityEval:    AuthorityEvalNone,
		DenialCodes:      []DenialCode{DenialForbidden, DenialResourceNotFound},
		TestRefs: []TestRef{
			{Package: "pkg/hub", Function: "TestVoiceContinuityHTTP_AuthorizationAndIsolation"},
		},
		Exemptions: []Exemption{{
			Kind:   ExemptionAuthenticationOnly,
			Reason: "Voice continuity status returns the caller's own reconciled voice send intents, playback lease status, and replay-offered reply IDs for their interactive human session; no project or agent permission applies",
			Scope:  "caller's own interactive voice continuity state",
			Waives: []WaivedObligation{WaiveBasePermission},
		}},
		Bearer: SessionOnly(ReasonInteractiveState),
	},
}
