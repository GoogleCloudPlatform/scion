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
}
