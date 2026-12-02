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

import "context"

// messageAncestorProjectAccess reports whether a full-session local user
// sender (PrincipalKindUser or PrincipalKindDev, not a UAT holder) holds
// active access to projectID for agent.message on target, using
// ProjectTargetAdmission: current membership, or system authority that
// applies to the target. It gates the messaging ancestry allow in
// authorizeUserToAgent, mirroring the project-access stage of
// uatMessageGate. A UAT holder is already checked by uatMessageGate and
// reports admitted. Every other principal kind reports not admitted, so an
// unclassified identity never receives the ancestry allow.
//
// It returns (false, false) when the user lacks access or the target does
// not resolve to projectID, and (false, true) for a store or resolution
// fault, which the caller denies on.
func (a *AuthzService) messageAncestorProjectAccess(ctx context.Context, sender Identity, projectID string, target Resource) (admitted bool, fault bool) {
	if _, scoped := sender.(*ScopedUserIdentity); scoped {
		return true, false
	}
	principal := principalContextForIdentity(sender)
	if principal.Kind != PrincipalKindUser && principal.Kind != PrincipalKindDev {
		return false, false
	}
	res, err := a.ProjectTargetAdmission(ctx, principal, projectID, "agent.message", target, nil)
	if err != nil {
		if isProjectAccessLookupFault(err) {
			if a.logger != nil {
				logAuthzCheckFault(ctx, a.logger, "message_ancestry_project_access",
					"message ancestry project access check failed (fail-closed)", err,
					"project_id", projectID)
			}
			return false, true
		}
		return false, false
	}
	return res.Admitted, false
}

// uatMessageGate runs the bearer gate for agent.message on target for a
// UAT-backed sender: the boundary is valid and allows the target's scope,
// the ceiling allows agent.message, and for a project target the holder
// currently has access to that project. It returns nil when every stage
// passes. A nil scoped identity denies at entry with the reason the bearer
// gate gives a missing credential. User message authorization calls it
// before any ancestry or project-owner allow, so no messaging allow reaches
// a target outside the token's boundary or the holder's current project
// access.
func (a *AuthzService) uatMessageGate(ctx context.Context, scoped *ScopedUserIdentity, target Resource) *Decision {
	if scoped == nil {
		return &Decision{Allowed: false, Reason: bearerReasonProjectAccessDenied}
	}
	principal := principalContextForIdentity(scoped)
	in, _ := bearerGateInputsFor(principal, CredentialContext{})
	return a.evaluateBearerGate(ctx, principal, in, target, TargetScopeEvidence{}, ActionMessage, "agent.message", nil, nil)
}
