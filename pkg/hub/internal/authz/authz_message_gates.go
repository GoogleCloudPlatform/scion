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

package authz

import (
	"context"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	principal2 "github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
)

// MessageAncestorProjectAccess reports whether a full-session local user
// sender (PrincipalKindUser or PrincipalKindDev, not a UAT holder) holds
// active access to projectID for agent.message on target, using
// ProjectTargetAdmission: current membership, or system authority that
// applies to the target. It gates the messaging ancestry allow in
// authorizeUserToAgent, mirroring the project-access stage of
// UatMessageGate. A UAT holder is already checked by UatMessageGate and
// reports admitted. Every other principal kind reports not admitted, so an
// unclassified identity never receives the ancestry allow.
//
// It returns (false, false) when the user lacks access or the target does
// not resolve to projectID, and (false, true) for a store or resolution
// fault, which the caller denies on.
func (a *AuthzService) MessageAncestorProjectAccess(ctx context.Context, sender principal2.Identity, projectID string, target authzkernel.Resource) (admitted bool, fault bool) {
	if _, scoped := sender.(*principal2.ScopedUserIdentity); scoped {
		return true, false
	}
	principal := a.PrincipalContext(sender)
	if principal.Kind != authzkernel.PrincipalKindUser && principal.Kind != authzkernel.PrincipalKindDev {
		return false, false
	}
	res, err := a.ProjectTargetAdmission(ctx, principal, projectID, "agent.message", target, nil)
	if err != nil {
		if IsProjectAccessLookupFault(err) {
			if a.logger != nil {
				a.logCheckFault(ctx, "message_ancestry_project_access",
					"message ancestry project access check failed (fail-closed)", err,
					"project_id", projectID)
			}
			return false, true
		}
		return false, false
	}
	return res.Admitted, false
}

// UatMessageGate runs the bearer gate for agent.message on target for a
// UAT-backed sender: the boundary is valid and allows the target's scope,
// the ceiling allows agent.message, and for a project target the holder
// currently has access to that project. It returns nil when every stage
// passes. A nil scoped identity denies at entry with the reason the bearer
// gate gives a missing credential. User message authorization calls it
// before any ancestry or project-owner allow, so no messaging allow reaches
// a target outside the token's boundary or the holder's current project
// access.
func (a *AuthzService) UatMessageGate(ctx context.Context, scoped *principal2.ScopedUserIdentity, target authzkernel.Resource) *Decision {
	if scoped == nil {
		return &Decision{Allowed: false, Reason: BearerReasonProjectAccessDenied}
	}
	principal := a.PrincipalContext(scoped)
	in, _ := BearerGateInputsFor(principal, principal2.CredentialContext{})
	return a.EvaluateBearerGate(ctx, principal, in, target, TargetScopeEvidence{}, authzkernel.ActionMessage, "agent.message", nil, nil)
}
